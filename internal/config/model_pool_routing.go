package config

import "strings"

// SelectAuxModelPoolName selects a nonempty setting from the project layer
// before consulting the merged config.
func SelectAuxModelPoolName(merged, project *Config, name func(*Config) string) string {
	for _, cfg := range []*Config{project, merged} {
		if cfg != nil {
			if pool := strings.TrimSpace(name(cfg)); pool != "" {
				return pool
			}
		}
	}
	return ""
}

// AuxModelPoolRefs returns the first nonempty pool from the project layer or
// the merged config, keeping the configured order of its usable references.
func AuxModelPoolRefs(merged, project *Config, name string) []string {
	name = strings.TrimSpace(name)
	if name != "" {
		for _, cfg := range []*Config{project, merged} {
			if cfg != nil {
				if refs := TrimModelPoolRefs(cfg.ModelPools[name]); len(refs) != 0 {
					return refs
				}
			}
		}
	}
	return nil
}

func TrimModelPoolRefs(refs []string) []string {
	out := make([]string, 0, len(refs))
	for _, ref := range refs {
		if ref = strings.TrimSpace(ref); ref != "" {
			out = append(out, ref)
		}
	}
	return out
}
