// Package registry reads the fleet control plane's registry/hosts.yaml
// (read-only). Verification and labels never come from here; the
// ownership fields are read for the placement exclusion only.
package registry

import (
	"fmt"
	"os"

	"gopkg.in/yaml.v3"

	"github.com/hairglasses-oss/fleet-control-rpc/internal/controller/model"
)

type file struct {
	Version int     `yaml:"version"`
	Hosts   []entry `yaml:"hosts"`
}

type entry struct {
	Hid          string   `yaml:"hid"`
	RegistryName string   `yaml:"registry_name"`
	SSH          string   `yaml:"ssh"`
	Platform     string   `yaml:"platform"`
	Aliases      []string `yaml:"aliases"`
	Person       string   `yaml:"person"`
	Tier         string   `yaml:"tier"`
	OwnerClass   string   `yaml:"owner_class"`
	Scope        string   `yaml:"scope"`
	Content      []string `yaml:"receive-content-classes"`
	Transports   []string `yaml:"transports"`
}

// Load reads path and returns one RegistryHost per entry. It never writes.
func Load(path string) ([]model.RegistryHost, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("registry: read %s: %w", path, err)
	}
	var f file
	if err := yaml.Unmarshal(b, &f); err != nil {
		return nil, fmt.Errorf("registry: parse %s: %w", path, err)
	}
	if f.Version != 1 {
		return nil, fmt.Errorf("registry: %s: unsupported version %d (want 1)", path, f.Version)
	}
	out := make([]model.RegistryHost, 0, len(f.Hosts))
	seen := make(map[string]int, len(f.Hosts))
	for i, e := range f.Hosts {
		if e.Hid == "" {
			return nil, fmt.Errorf("registry: %s: host entry %d has no hid", path, i)
		}
		if j, dup := seen[e.Hid]; dup {
			return nil, fmt.Errorf("registry: %s: duplicate hid %q (entries %d and %d)", path, e.Hid, j, i)
		}
		seen[e.Hid] = i
		out = append(out, model.RegistryHost{
			Hid:            e.Hid,
			RegistryName:   e.RegistryName,
			SSHAlias:       e.SSH,
			Platform:       e.Platform,
			Aliases:        e.Aliases,
			Person:         e.Person,
			Tier:           e.Tier,
			OwnerClass:     e.OwnerClass,
			Scope:          e.Scope,
			ContentClasses: e.Content,
			Transports:     e.Transports,
		})
	}
	return out, nil
}
