package biz

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"hash"
	"time"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/statisticsrevision"
)

// Source writes and revision changes commit together. Refresh checks these
// small revision rows; it never downloads historical requests to hash them.
func (s *ConsumptionService) consumptionFingerprint(ctx context.Context, query consumptionDayQuery) (string, error) {
	rows, err := readStatisticsRevisions(ctx, s.client, query.Project, query.Start, query.End, query.Filter.Dimension)
	if err != nil {
		return "", err
	}
	return statisticsFingerprint(rows, query.Start, query.End, query.Version), nil
}

func readStatisticsRevisions(ctx context.Context, client *ent.Client, projectID int, start, end time.Time, dimensions ...ConsumptionDimension) ([]*ent.StatisticsRevision, error) {
	q := client.StatisticsRevision.Query().Where(statisticsrevision.Or(
		statisticsrevision.OccurredAtEQ(time.Unix(0, 0).UTC()),
		statisticsrevision.And(statisticsrevision.OccurredAtGTE(start.UTC().Truncate(time.Hour)), statisticsrevision.OccurredAtLT(end)),
	))
	if projectID > 0 {
		q.Where(statisticsrevision.ProjectIDIn(0, projectID))
	}
	fields := []string{statisticsrevision.FieldProjectID, statisticsrevision.FieldOccurredAt, statisticsrevision.FieldVersion}
	if len(dimensions) != 0 {
		fields = append(fields, statisticsrevision.FieldMetadataVersions)
	}
	rows, err := q.Select(fields...).Order(ent.Asc(statisticsrevision.FieldProjectID), ent.Asc(statisticsrevision.FieldOccurredAt)).All(ctx)
	if err != nil || len(dimensions) == 0 {
		return rows, err
	}
	selected := rows[:0]
	for _, row := range rows {
		if row.OccurredAt.Equal(time.Unix(0, 0)) {
			row.Version = dimensionMetadataVersion(row, dimensions[0])
			if row.Version == "" {
				continue
			}
		}
		selected = append(selected, row)
	}
	return selected, nil
}

type revisionDigest struct {
	sum hash.Hash
	enc *json.Encoder
}

func newRevisionDigest(version int) revisionDigest {
	sum := sha256.New()
	enc := json.NewEncoder(sum)
	_ = enc.Encode(version)
	return revisionDigest{sum, enc}
}

func (d revisionDigest) add(row *ent.StatisticsRevision) {
	if row.OccurredAt.Equal(time.Unix(0, 0)) {
		_ = d.enc.Encode([]any{row.ProjectID, row.Version})
	} else {
		_ = d.enc.Encode([]any{row.ProjectID, row.OccurredAt.Unix(), row.Version})
	}
}

func (d revisionDigest) hex(n int) string {
	return hex.EncodeToString(d.sum.Sum(nil)[:n])
}

func statisticsFingerprint(rows []*ent.StatisticsRevision, start, end time.Time, version int) string {
	metadata, data := newRevisionDigest(version), newRevisionDigest(version)
	start = start.UTC().Truncate(time.Hour)
	for _, row := range rows {
		if row.OccurredAt.Equal(time.Unix(0, 0)) {
			metadata.add(row)
		} else if !row.OccurredAt.Before(start) && row.OccurredAt.Before(end) {
			data.add(row)
		}
	}
	return metadata.hex(16) + ":" + data.hex(15)
}

func sameStatisticsMetadata(a, b string) bool {
	return len(a) == 63 && len(b) == 63 && a[:32] == b[:32]
}

// 只将小时修订分给覆盖它的报表日。半小时时区里，跨本地午夜的 UTC 小时影响相邻两天。
func statisticsDayVersions(rows []*ent.StatisticsRevision, dates []time.Time, version int) []string {
	if len(dates) == 1 {
		start := dates[0]
		return []string{statisticsFingerprint(rows, start, nextConsumptionDay(start), version)}
	}
	daysByHour := make(map[int64][]int)
	for i, start := range dates {
		end := nextConsumptionDay(start)
		for hour := start.UTC().Truncate(time.Hour); hour.Before(end); hour = hour.Add(time.Hour) {
			key := hour.Unix()
			daysByHour[key] = append(daysByHour[key], i)
		}
	}
	var metadata []*ent.StatisticsRevision
	byDay := make([][]*ent.StatisticsRevision, len(dates))
	for _, row := range rows {
		if row.OccurredAt.Equal(time.Unix(0, 0)) {
			metadata = append(metadata, row)
			continue
		}
		for _, i := range daysByHour[row.OccurredAt.Truncate(time.Hour).Unix()] {
			byDay[i] = append(byDay[i], row)
		}
	}
	versions := make([]string, len(dates))
	for i, start := range dates {
		versions[i] = statisticsFingerprint(append(byDay[i], metadata...), start, nextConsumptionDay(start), version)
	}
	return versions
}
