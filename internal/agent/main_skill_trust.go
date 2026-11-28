package agent

import (
	"fmt"
	"strings"

	"github.com/keakon/chord/internal/skill"
)

// ProjectSkillLoader returns a skill parsed from the declaration bytes that
// were checked against the authorized project input set.
type ProjectSkillLoader func(meta *skill.Meta) (*skill.Skill, error)

// SetProjectSkillLoader installs the loader before the event loop starts.
func (a *MainAgent) SetProjectSkillLoader(loader ProjectSkillLoader) {
	a.projectSkillLoader = loader
}

func (a *MainAgent) loadProjectSkill(meta *skill.Meta) (*skill.Skill, error) {
	var sk *skill.Skill
	var err error
	if a == nil || a.projectSkillLoader == nil {
		sk, err = skill.LoadSkill(meta.Location)
	} else {
		sk, err = a.projectSkillLoader(meta)
	}
	if err != nil {
		return nil, err
	}
	if sk.Name != meta.Name {
		return nil, fmt.Errorf("skill %q not found", meta.Name)
	}
	if a != nil && skill.PathActivationDescriptor(meta).Revision != skill.PathActivationDescriptor(&sk.Meta).Revision {
		a.skillsMu.Lock()
		for i, entry := range a.loadedSkills {
			if entry.Name == meta.Name && entry.Location == meta.Location &&
				skill.PathActivationDescriptor(entry).Revision == skill.PathActivationDescriptor(meta).Revision {
				copyMeta := sk.Meta
				a.loadedSkills[i] = &copyMeta
				a.markRuntimeSurfaceDirty()
				break
			}
		}
		a.skillsMu.Unlock()
	}
	return sk, nil
}

func (a *MainAgent) loadModelSkill(name string, visible []*skill.Meta) (*skill.Skill, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, fmt.Errorf("skill name is required")
	}
	for _, meta := range visible {
		if meta.Name != name {
			continue
		}
		sk, err := a.loadProjectSkill(meta)
		if err != nil {
			if !skill.ModelInvocable(meta) {
				break
			}
			return nil, err
		}
		if skill.ModelInvocable(&sk.Meta) {
			return sk, nil
		}
		break
	}
	return nil, fmt.Errorf("skill %q not found", name)
}
