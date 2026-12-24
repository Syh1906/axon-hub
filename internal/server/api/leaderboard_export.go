package api

import (
	"errors"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/internal/server/plugin"
)

type LeaderboardExportHandler struct {
	plugins *plugin.Manager
	service *biz.ConsumptionService
	slots   chan struct{}
}

func NewLeaderboardExportHandler(service *biz.ConsumptionService, plugins *plugin.Manager) *LeaderboardExportHandler {
	return &LeaderboardExportHandler{service: service, plugins: plugins, slots: make(chan struct{}, 2)}
}

type leaderboardExportInput struct {
	GroupRevision                    string
	report                           *plugin.GroupReport
	Dimension                        biz.ConsumptionDimension
	Metric                           biz.ConsumptionMetric
	Period                           biz.ConsumptionPeriod
	ProjectID                        *string
	StartDate, EndDate, Search, Sort *string
	GroupRef, Limit                  *int
	Descending, Details, CountOnly   bool
	Providers                        []string
	Snapshot                         biz.RankingSnapshot
	Workbook                         workbookLayout
}

func (in *leaderboardExportInput) filter() (biz.ConsumptionFilter, error) {
	filter := biz.ConsumptionFilter{Dimension: in.Dimension, Metric: in.Metric, Period: in.Period,
		StartDate: in.StartDate, EndDate: in.EndDate, Search: in.Search, GroupRef: in.GroupRef}
	if in.ProjectID != nil {
		id, err := objects.ParseGUID(*in.ProjectID)
		if err != nil || id.Type != ent.TypeProject || id.ID <= 0 {
			return filter, errors.New("invalid project")
		}
		filter.ProjectID = &id
	}
	if in.Limit != nil && *in.Limit <= 0 {
		return filter, errors.New("invalid limit")
	}
	if in.Details && in.Dimension == biz.ConsumptionDimensionModel {
		return filter, errors.New("model ranking already contains model rows")
	}
	if err := filter.Dimension.UnmarshalGQL(string(in.Dimension)); err != nil {
		return filter, err
	}
	if err := filter.Metric.UnmarshalGQL(string(in.Metric)); err != nil {
		return filter, err
	}
	if err := filter.Period.UnmarshalGQL(string(in.Period)); err != nil {
		return filter, err
	}
	if err := in.Workbook.validate(in.Dimension, in.Metric, in.Sort); err != nil {
		return filter, err
	}
	return filter, nil
}

func (h *LeaderboardExportHandler) Download(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 64<<10)
	var in leaderboardExportInput
	if err := c.ShouldBindJSON(&in); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"code": "invalid"})
		return
	}
	filter, err := in.filter()
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"code": "invalid"})
		return
	}
	select {
	case h.slots <- struct{}{}:
		defer func() { <-h.slots }()
	default:
		c.JSON(http.StatusTooManyRequests, gin.H{"code": "busy"})
		return
	}
	ctx := c.Request.Context()
	ranking, err := h.service.ExportRanking(ctx, filter, in.Snapshot, in.Sort, in.Descending, in.Providers, in.Limit, in.Details && !in.CountOnly)
	switch {
	case errors.Is(err, biz.ErrLeaderboardPermission):
		c.JSON(http.StatusForbidden, gin.H{"code": "forbidden"})
		return
	case errors.Is(err, biz.ErrRankingChanged), errors.Is(err, biz.ErrRankingPending):
		c.JSON(http.StatusConflict, gin.H{"code": "refresh"})
		return
	case errors.Is(err, biz.ErrExportTooLarge):
		c.JSON(http.StatusUnprocessableEntity, gin.H{"code": "limit", "max": biz.MaxLeaderboardExportRows})
		return
	case err != nil:
		_ = c.Error(err)
		c.JSON(http.StatusInternalServerError, gin.H{"code": "failed"})
		return
	}
	if in.CountOnly {
		c.JSON(http.StatusOK, gin.H{"modelCount": ranking.ModelCount()})
		return
	}
	month := plugin.IsGroupMonth(filter, ranking)
	if month {
		in.report, err = h.plugins.GroupReport(ctx, objects.GroupColumnsSlot, ranking, &plugin.GroupExport{
			Revision: in.GroupRevision,
			Locale:   in.Workbook.label("zh", "en"),
		})
		if err != nil {
			if errors.Is(err, biz.ErrRankingChanged) {
				c.JSON(http.StatusConflict, gin.H{"code": "refresh"})
			} else {
				_ = c.Error(err)
				c.JSON(http.StatusInternalServerError, gin.H{"code": "failed"})
			}
			return
		}
	} else if in.GroupRevision != "" {
		c.JSON(http.StatusConflict, gin.H{"code": "refresh"})
		return
	}
	buf, err := createRankingWorkbook(ctx, ranking, in)
	if err != nil {
		_ = c.Error(err)
		c.JSON(http.StatusInternalServerError, gin.H{"code": "failed"})
		return
	}
	if month {
		if err := h.plugins.CheckGroupRevision(ctx, objects.GroupColumnsSlot, in.GroupRevision); err != nil {
			_ = c.Error(err)
			c.JSON(http.StatusConflict, gin.H{"code": "refresh"})
			return
		}
	}
	filename := "leaderboard-" + strings.ToLower(string(in.Dimension)) + "-" + ranking.ResolvedAt.UTC().Format("20060102") + ".xlsx"
	c.Header("Content-Disposition", `attachment; filename="`+filename+`"`)
	c.Data(http.StatusOK, "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet", buf.Bytes())
}
