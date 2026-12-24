package api

import (
	"bytes"
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/xuri/excelize/v2"
)

type workbookColumn struct{ Key, Title string }

type workbookLayout struct {
	Locale, Entity, Scope string
	Decimals              *int
	Columns               []workbookColumn
}

func (l workbookLayout) validate(dim biz.ConsumptionDimension, metric biz.ConsumptionMetric, sort *string) error {
	if len(l.Columns) == 0 || len(l.Columns) > 16 || l.Entity == "" || (l.Decimals != nil && (*l.Decimals < 0 || *l.Decimals > 8)) {
		return errors.New("invalid workbook layout")
	}
	seen := make(map[string]bool, len(l.Columns))
	for _, c := range l.Columns {
		if _, ok := (biz.ConsumptionMetrics{}).RankingMetric(c.Key); !ok || c.Title == "" || seen[c.Key] {
			return errors.New("invalid workbook column")
		}
		if c.Key == "channelCost" && (dim != biz.ConsumptionDimensionChannel || metric != biz.ConsumptionMetricCost) {
			return errors.New("invalid channel cost column")
		}
		seen[c.Key] = true
	}
	if sort != nil && !seen[*sort] {
		return errors.New("invalid sort column")
	}
	return nil
}

func (l workbookLayout) label(zh, en string) string {
	if strings.HasPrefix(l.Locale, "zh") {
		return zh
	}
	return en
}

type rankingSheet struct {
	writer *excelize.StreamWriter
	line   int
	row    []any
}

func (sheet *rankingSheet) append(values []any) error {
	sheet.line++
	return sheet.writer.SetRow("A"+strconv.Itoa(sheet.line), values)
}

func createRankingWorkbook(ctx context.Context, result *biz.ConsumptionResult, in leaderboardExportInput) (*bytes.Buffer, error) {
	l := in.Workbook
	f := excelize.NewFile()
	defer f.Close()
	summary := l.label("排行榜", "Ranking")
	if err := f.SetSheetName("Sheet1", summary); err != nil {
		return nil, err
	}
	header, err := f.NewStyle(&excelize.Style{Font: &excelize.Font{Bold: true}, Fill: excelize.Fill{Type: "pattern", Pattern: 1, Color: []string{"EBEFF3"}}})
	if err != nil {
		return nil, err
	}
	styles := make([]int, len(l.Columns))
	formats := map[string]int{}
	for i, col := range l.Columns {
		format := exportNumberFormat(col.Key, l.Decimals)
		id, ok := formats[format]
		if !ok {
			id, err = f.NewStyle(&excelize.Style{CustomNumFmt: &format})
			if err != nil {
				return nil, err
			}
			formats[format] = id
		}
		styles[i] = id
	}
	loc, err := time.LoadLocation(result.Timezone)
	if err != nil {
		return nil, err
	}
	period := l.label("全部历史", "All history")
	if result.RangeStart != nil {
		period = result.RangeStart.In(loc).Format(time.DateOnly) + " – " + result.RangeEnd.Add(-time.Nanosecond).In(loc).Format(time.DateOnly)
	}
	meta := [][]any{{l.Scope}, {period + " · " + result.Timezone + " · " + result.CurrencyCode}, {l.label("统计时间", "Snapshot time") + " · " + result.ResolvedAt.In(loc).Format(time.DateTime)}}

	if in.report != nil {
		for _, b := range in.report.Blocks {
			if len(b.Fields) > 0 {
				meta = append(meta, []any{b.PluginID + " · " + b.Version})
			}
		}
	}
	main, err := openRankingSheet(f, summary, false, in, meta, header)
	if err != nil {
		return nil, err
	}
	var detail *rankingSheet
	if in.Details {
		detail, err = openRankingSheet(f, l.label("模型明细", "Model details"), true, in, meta, header)
		if err != nil {
			return nil, err
		}
	}
	put := func(s *rankingSheet, rank int, entry *biz.ConsumptionEntry, model string, metrics biz.ConsumptionMetrics) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		row := s.row
		pos := 1
		row[0] = rank
		if entry != nil {
			row[pos], row[pos+1] = entry.ID.ID, entry.Name
			pos += 2
		}
		if entry == nil || s == detail {
			row[pos] = model
			pos++
		}
		for i, col := range l.Columns {
			value, _ := metrics.RankingMetric(col.Key)
			if col.Key == "totalCost" {
				hiddenModelCost := s == detail && in.Dimension != biz.ConsumptionDimensionChannel && in.Metric == biz.ConsumptionMetricCache
				unknownCost := metrics.UnpricedRequestCount > 0 && metrics.PricedRequestCount == 0 && metrics.TotalCost == 0
				if hiddenModelCost || unknownCost {
					value = nil
				}
			}
			row[pos+i] = nil
			if value != nil {
				number := *value
				if col.Key == "cacheCoefficient" {
					number /= 10000
				}
				row[pos+i] = excelize.Cell{StyleID: styles[i], Value: number}
			}
		}
		if in.report != nil && s == main {
			pos += len(l.Columns)
			for _, b := range in.report.Blocks {
				if len(b.Fields) == 0 {
					continue
				}
				for j, field := range b.Fields {
					value := b.Rows[rank-1][j]
					if value != nil && field.Type == "money" {
						value = excelize.Cell{StyleID: formats[exportNumberFormat("totalCost", l.Decimals)], Value: value}
					}
					row[pos] = value
					pos++
				}
			}
		}
		return s.append(row)
	}
	if in.Dimension == biz.ConsumptionDimensionModel {
		for i, m := range result.ModelEntries {
			if err = put(main, i+1, nil, m.Model, m.Metrics); err != nil {
				return nil, err
			}
		}
	} else {
		for i, e := range result.Entries {
			if err = put(main, i+1, e, "", e.Metrics); err != nil {
				return nil, err
			}
			if detail != nil {
				for _, m := range e.Models {
					if err = put(detail, i+1, e, m.Model, m.Metrics); err != nil {
						return nil, err
					}
				}
			}
		}
	}
	if err = main.writer.Flush(); err != nil {
		return nil, err
	}
	if detail != nil {
		if err = detail.writer.Flush(); err != nil {
			return nil, err
		}
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	return f.WriteToBuffer()
}

func openRankingSheet(f *excelize.File, name string, detail bool, in leaderboardExportInput, meta [][]any, header int) (*rankingSheet, error) {
	l := in.Workbook
	if detail {
		if _, err := f.NewSheet(name); err != nil {
			return nil, err
		}
	}
	w, err := f.NewStreamWriter(name)
	if err != nil {
		return nil, err
	}
	titles := []string{l.label("排名", "Rank")}
	if in.Dimension != biz.ConsumptionDimensionModel {
		titles = append(titles, "ID")
	}
	titles = append(titles, l.Entity)
	if detail {
		titles = append(titles, l.label("模型", "Model"))
	}
	for _, c := range l.Columns {
		titles = append(titles, c.Title)
	}
	if !detail && in.report != nil {
		for _, b := range in.report.Blocks {
			for _, field := range b.Fields {
				titles = append(titles, field.Title.Localize(l.Locale))
			}
		}
	}
	if err = w.SetColWidth(1, len(titles), 20); err != nil {
		return nil, err
	}
	s := &rankingSheet{writer: w, row: make([]any, len(titles))}
	for _, r := range meta {
		if err = s.append(r); err != nil {
			return nil, err
		}
	}
	for i, title := range titles {
		s.row[i] = excelize.Cell{StyleID: header, Value: title}
	}
	if err = s.append(s.row); err != nil {
		return nil, err
	}
	return s, nil
}

func exportNumberFormat(key string, decimals *int) string {
	switch key {
	case "successRate", "cacheHitRate":
		return "0.0%"
	case "cacheCoefficient":
		return "0.00"
	case "avgTokensPerSecond":
		return `0.0" tok/s"`
	case "avgFirstTokenMs":
		return `#,##0" ms"`
	case "totalCost", "channelCost", "billedCost", "avgCostPerRequest", "avgCostPerMillionTokens":
		if decimals == nil {
			return "#,##0.0000##"
		}
		if *decimals == 0 {
			return "#,##0"
		}
		return "#,##0." + strings.Repeat("0", *decimals)
	default:
		return "#,##0"
	}
}
