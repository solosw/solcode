package config

// ToolSearchConfig controls on-demand tool discovery. Omitted enabled keeps
// discovery off and sends all enabled, model-visible tools directly; true
// opts into the compact catalog with on-demand discovery.
type ToolSearchConfig struct {
	Enabled *bool `json:"enabled,omitempty"`
}

func (cfg Config) ToolSearchEnabled() bool {
	return cfg.ToolSearch.Enabled != nil && *cfg.ToolSearch.Enabled
}
