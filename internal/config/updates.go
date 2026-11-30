package config

// UpdatesConf is Settings → About → "Tell me when a new version is out".
// When on, AI Hub asks GitHub once a day for its newest release and shows
// admins a bar when one is out. It is the only request AI Hub makes that no
// one asked for, so the README says so, and one switch turns it off. It
// applies at once: the check reads it before every request.
type UpdatesConf struct {
	// Check is the switch. Unset means on.
	Check *bool `yaml:"check,omitempty" json:"check,omitempty"`
}

// On reports whether the daily check runs.
func (u UpdatesConf) On() bool { return u.Check == nil || *u.Check }

// UpdateCheckOn reports whether the daily update check is on now.
func (cfg *Config) UpdateCheckOn() bool {
	cfg.Mu.RLock()
	defer cfg.Mu.RUnlock()
	return cfg.Updates.On()
}
