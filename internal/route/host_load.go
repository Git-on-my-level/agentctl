package route

import (
	"encoding/json"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/Git-on-my-level/agentctl/internal/config"
)

// PublishedLinkedHosts joins the fleet snapshot with configured host identities.
// A load publisher cannot introduce a new routing destination.
func PublishedLinkedHosts(home string, profile config.Profile, now time.Time) []LinkedHost {
	if home == "" || profile.Route == nil || profile.Route.ThisHost == "" {
		return nil
	}
	file, err := os.OpenFile(filepath.Join(home, ".local/state/capacity/host-load.json"), os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil
	}
	defer file.Close()
	const maxBytes = 64 << 10
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxBytes {
		return nil
	}
	data, err := io.ReadAll(io.LimitReader(file, maxBytes+1))
	var snapshot struct {
		Version   int       `json:"schema_version"`
		Generated time.Time `json:"generated_at"`
		Hosts     map[string]struct {
			Load5 *float64 `json:"load5"`
			Cores int      `json:"cores"`
		} `json:"hosts"`
	}
	if err != nil || len(data) > maxBytes || json.Unmarshal(data, &snapshot) != nil || snapshot.Version != 1 || snapshot.Generated.After(now) || now.Sub(snapshot.Generated) > 15*time.Minute {
		return nil
	}
	var linked []LinkedHost
	for _, name := range slices.Sorted(maps.Keys(snapshot.Hosts)) {
		sample := snapshot.Hosts[name]
		if sample.Cores <= 0 || sample.Load5 == nil || *sample.Load5 < 0 || name == "" {
			return nil
		}
		host, known, err := knownHost(name, profile)
		if err != nil || !known || strings.EqualFold(host, profile.Route.ThisHost) {
			continue
		}
		if profile.RoutingPolicy != nil && len(profile.RoutingPolicy.LinkedHosts) > 0 && !slices.Contains(profile.RoutingPolicy.LinkedHosts, host) {
			continue
		}
		value := *sample.Load5 / float64(sample.Cores)
		linked = append(linked, LinkedHost{Host: host, LoadPerCPU: &value})
	}
	return linked
}
