package types

// BackendSetting is an option in the settings of a backend. The configuration
// schema is generated from the ones that a backend exports.
type BackendSetting struct {
	Name        string
	Description string
	Default     string // Empty if it is not a fixed value
	Bool        bool   // Accepts the values of strconv.ParseBool
	Required    bool
}

// Get returns the setting's value, or its default if it is not set.
func (s BackendSetting) Get(settings map[string]string) string {
	if v := settings[s.Name]; v != "" {
		return v
	}
	return s.Default
}
