package biz

// Read switches do not stop maintenance: a site can prepare cumulative rows while
// serving the existing daily ranking, then move or roll back each entry separately.
type ConsumptionConfig struct {
	AllTimeReads           ConsumptionAllTimeReadConfig `conf:"all_time_reads" yaml:"all_time_reads" json:"all_time_reads"`
	PauseRollupMaintenance bool                         `conf:"pause_rollup_maintenance" yaml:"pause_rollup_maintenance" json:"pause_rollup_maintenance"`
}

type ConsumptionAllTimeReadConfig struct {
	SiteChannels      bool `conf:"site_channels" yaml:"site_channels" json:"site_channels"`
	ProjectUsage      bool `conf:"project_usage" yaml:"project_usage" json:"project_usage"`
	OtherLeaderboards bool `conf:"other_leaderboards" yaml:"other_leaderboards" json:"other_leaderboards"`
}

func (s *ConsumptionService) usesConsumptionRollup(input ConsumptionFilter, projectUsage bool) bool {
	if input.Period != ConsumptionPeriodAll || s.config.PauseRollupMaintenance {
		return false
	}
	if projectUsage {
		return s.config.AllTimeReads.ProjectUsage
	}
	if input.channelCostRanking() && input.ProjectID == nil {
		return s.config.AllTimeReads.SiteChannels
	}
	return s.config.AllTimeReads.OtherLeaderboards
}
