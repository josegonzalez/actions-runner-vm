// Package lxc holds what the Incus and LXD backends share, since both CLIs
// print instances in the same format.
package lxc

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/josegonzalez/actions-runner-vm/internal/types"
)

type instance struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	// State is null when the instance's state could not be read
	State *struct {
		Network map[string]struct {
			Addresses []struct {
				Family  string `json:"family"`
				Address string `json:"address"`
				Scope   string `json:"scope"`
			} `json:"addresses"`
		} `json:"network"`
	} `json:"state"`
}

// ParseList returns the named instance from the output of `list --format json`.
// The CLIs treat the name as a filter that also matches longer names, so the
// output can contain other instances.
func ParseList(output []byte, name string) (*types.Instance, error) {
	var instances []instance
	if err := json.Unmarshal(output, &instances); err != nil {
		return nil, fmt.Errorf("failed to parse instance list: %w", err)
	}

	for _, inst := range instances {
		if inst.Name == name {
			return &types.Instance{
				ID:         inst.Name,
				Name:       inst.Name,
				Status:     inst.status(),
				IPAddress:  inst.ipAddress(),
				BackendRef: inst.Name,
			}, nil
		}
	}
	return nil, fmt.Errorf("instance not found: %s", name)
}

func (i instance) status() types.InstanceStatus {
	switch strings.ToLower(i.Status) {
	case "running":
		return types.StatusRunning
	case "starting":
		return types.StatusStarting
	case "stopping":
		return types.StatusStopping
	}
	return types.StatusStopped
}

// ipAddress returns the first global IPv4 address by interface name.
func (i instance) ipAddress() string {
	if i.State == nil {
		return ""
	}

	names := make([]string, 0, len(i.State.Network))
	for name := range i.State.Network {
		// Docker's bridges inside the instance are not reachable from outside
		if name != "docker0" && !strings.HasPrefix(name, "br-") {
			names = append(names, name)
		}
	}
	sort.Strings(names)

	for _, name := range names {
		for _, addr := range i.State.Network[name].Addresses {
			if addr.Family == "inet" && addr.Scope == "global" {
				return addr.Address
			}
		}
	}
	return ""
}
