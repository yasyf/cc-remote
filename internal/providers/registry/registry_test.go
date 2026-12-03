package registry_test

import (
	"errors"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/yasyf/cc-remote/internal/providers"
	"github.com/yasyf/cc-remote/internal/providers/boat"
	"github.com/yasyf/cc-remote/internal/providers/namespace"
	"github.com/yasyf/cc-remote/internal/providers/registry"
	"github.com/yasyf/cc-remote/internal/providers/sprites"
)

func host(t *testing.T) registry.Host {
	dir := t.TempDir()
	return registry.Host{StateDir: filepath.Join(dir, "state"), Helper: "/opt/cc-remote"}
}

func spritesSection(cli string) func(any) error {
	return func(into any) error {
		config := into.(*sprites.Config)
		config.Org = "acme"
		if cli != "" {
			config.CLI = cli
		}
		return nil
	}
}

func namespaceSection(into any) error {
	config := into.(*namespace.Config)
	config.Endpoint = "https://us.compute.namespaceapis.com"
	config.Platform = "linux/amd64"
	config.ExportPort = 18766
	config.VolumeSizeGB = 125
	config.Duration = 4 * time.Hour
	config.CallTimeout = time.Minute
	config.ReadyTimeout = 10 * time.Minute
	return nil
}

func TestNewSprites(t *testing.T) {
	h := host(t)
	tests := []struct {
		name    string
		section func(any) error
		wantCLI string
	}{
		{"default CLI", spritesSection(""), sprites.DefaultCLI},
		{"configured CLI", spritesSection("/opt/bin/sprite"), "/opt/bin/sprite"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			provider, err := registry.New(sprites.Name, h, tt.section)
			if err != nil {
				t.Fatal(err)
			}
			got := provider.(*sprites.Provider).Config
			want := sprites.Config{
				Org:      "acme",
				CLI:      tt.wantCLI,
				StateDir: h.StateDir,
				Helper:   h.Helper,
			}
			if got != want {
				t.Errorf("config = %+v, want %+v", got, want)
			}
			wantTraits := providers.Traits{TailnetMode: providers.TailnetKernel, Supervisor: providers.SupervisorSpriteEnv, GoBuildJobs: 3, CargoBuildJobs: 2, GoMemoryLimit: 3 << 29, BuildCacheFloor: 3 << 30, MemoryMax: 8 << 30, MemoryHigh: 15 << 29, LocalDisk: "/tmp", LocalDiskReserve: 13 << 29, LocalDiskSkip: []string{".local/share/claude", ".codex/packages/standalone", ".local/share/cursor-agent", ".local/bin/agent", ".local/bin/cursor-agent", ".local/bin/copilot", ".local/bin/agy", ".local/bin/muse", ".local/bin/muse-bin-*", ".grok", ".local/bin/grok", ".pi", ".local/bin/pi"}}
			if traits := provider.Traits(); !reflect.DeepEqual(traits, wantTraits) {
				t.Errorf("Traits() = %+v, want %+v", traits, wantTraits)
			}
		})
	}
}

func TestNewNamespace(t *testing.T) {
	h := host(t)
	provider, err := registry.New(namespace.Name, h, namespaceSection)
	if err != nil {
		t.Fatal(err)
	}
	got := provider.(*namespace.Provider).Config
	if got.CLI != "nsc" || got.Container != "agent" || got.StateDir != h.StateDir || got.Endpoint != "https://us.compute.namespaceapis.com" {
		t.Errorf("config = %+v, want the nsc CLI, the agent container, the configured endpoint, and the host state dir", got)
	}
	wantTraits := providers.Traits{
		TailnetMode: providers.TailnetUserspace,
		Supervisor:  providers.SupervisorSetsid,
		Platform:    "linux/amd64",
	}
	if traits := provider.Traits(); !reflect.DeepEqual(traits, wantTraits) {
		t.Errorf("Traits() = %+v, want %+v", traits, wantTraits)
	}
}

func TestNewBoat(t *testing.T) {
	h := host(t)
	provider, err := registry.New(boat.Name, h, func(any) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	got := provider.(*boat.Provider).Config
	if got.TTL != boat.DefaultTTL || got.StateDir != h.StateDir {
		t.Errorf("config = %+v, want default ttl %s and host state dir", got, boat.DefaultTTL)
	}
	wantTraits := providers.Traits{
		TailnetMode:       providers.TailnetKernel,
		Supervisor:        providers.SupervisorSystemd,
		Platform:          "linux/amd64",
		ManagedSystemBins: []string{"claude", "codex"},
		GoBuildJobs:       6,
		CargoBuildJobs:    4,
		GoMemoryLimit:     4 << 30,
		BuildCacheFloor:   3 << 30,
		MemoryMax:         15 << 30,
		MemoryHigh:        14 << 30,
	}
	if traits := provider.Traits(); !reflect.DeepEqual(traits, wantTraits) {
		t.Errorf("Traits() = %+v, want %+v", traits, wantTraits)
	}
}

func TestNewRejects(t *testing.T) {
	h := host(t)
	malformed := errors.New("field orgg not found")
	tests := []struct {
		name    string
		kind    string
		section func(any) error
		want    string
	}{
		{"unknown kind", "fly", spritesSection(""), `unknown provider kind "fly"; want sprites, namespace, or boat`},
		{"malformed section", sprites.Name, func(any) error { return malformed }, "providers.sprites: field orgg not found"},
		{"sprites without an org", sprites.Name, func(any) error { return nil }, "providers.sprites: sprites needs an org; set it in the sprites config"},
		{"boat with zero ttl", boat.Name, func(into any) error {
			into.(*boat.Config).TTL = 0
			return nil
		}, "providers.boat: boat ttl 0s must be between 1s and 720h0m0s"},
		{"namespace without timeouts", namespace.Name, func(into any) error {
			if err := namespaceSection(into); err != nil {
				return err
			}
			into.(*namespace.Config).ReadyTimeout = 0
			return nil
		}, "providers.namespace: namespace needs a positive callTimeout and readyTimeout"},
		{"namespace without an endpoint", namespace.Name, func(into any) error {
			if err := namespaceSection(into); err != nil {
				return err
			}
			into.(*namespace.Config).Endpoint = ""
			return nil
		}, `providers.namespace: namespace endpoint "" must be the https regional Compute API endpoint every lifecycle call uses`},
		{"namespace without a lifetime", namespace.Name, func(into any) error {
			if err := namespaceSection(into); err != nil {
				return err
			}
			into.(*namespace.Config).Duration = 0
			return nil
		}, "providers.namespace: namespace needs a positive volumeSizeGB and a positive duration, the finite lifetime each instance is created with"},
		{"namespace without an export port", namespace.Name, func(into any) error {
			if err := namespaceSection(into); err != nil {
				return err
			}
			into.(*namespace.Config).ExportPort = 0
			return nil
		}, "providers.namespace: namespace exportPort 0 must be the container port the Orca runtime listens on"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := registry.New(tt.kind, h, tt.section)
			if err == nil || err.Error() != tt.want {
				t.Errorf("New = %v, want %q", err, tt.want)
			}
		})
	}
	if _, err := registry.New(sprites.Name, h, func(any) error { return malformed }); !errors.Is(err, malformed) {
		t.Errorf("New does not wrap the section error: %v", err)
	}
}
