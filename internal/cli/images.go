package cli

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/yasyf/cc-remote/internal/config"
	"github.com/yasyf/cc-remote/internal/images"
	"github.com/yasyf/cc-remote/internal/providers"
	"github.com/yasyf/cc-remote/internal/providers/boat"
	"github.com/yasyf/cc-remote/internal/providers/namespace"
	"github.com/yasyf/cc-remote/internal/remote"
	"github.com/yasyf/cc-remote/internal/workspace"
)

const boatSnapshotScrub = `set -euo pipefail
sudo -n rm -rf /var/lib/tailscale
rm -rf \
  "$HOME/.aws" \
  "$HOME/.netrc" \
  "$HOME/.npmrc" \
  "$HOME/.docker/config.json" \
  "$HOME/.config/gh/hosts.yml" \
  "$HOME/.git-credentials" \
  "$HOME/.claude/.credentials.json" \
  "$HOME/.codex/auth.json"
for path in \
  /var/lib/tailscale \
  "$HOME/.aws" \
  "$HOME/.netrc" \
  "$HOME/.npmrc" \
  "$HOME/.docker/config.json" \
  "$HOME/.config/gh/hosts.yml" \
  "$HOME/.git-credentials" \
  "$HOME/.claude/.credentials.json" \
  "$HOME/.codex/auth.json" \
  "$HOME/.cc-remote/tailscaled.state" \
  "$HOME/.cc-remote/tailscaled.sock"; do
  if [ -e "$path" ] || [ -L "$path" ]; then
    echo "cc-remote: snapshot scrub left $path" >&2
    exit 1
  fi
done
`

func newImagesCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "images",
		Short: "Render, fingerprint, and build agent-host images from a tool inventory",
	}
	cmd.AddCommand(newImagesRenderCmd(), newImagesFingerprintCmd(), newImagesBuildCmd())
	return cmd
}

func newImagesRenderCmd() *cobra.Command {
	var inventoryPath, profile, platform, out string
	cmd := &cobra.Command{
		Use:   "render",
		Short: "Write one profile's provision and plugin scripts, and its Namespace image context under namespace/",
		Args:  cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			inventory, err := images.Load(inventoryPath)
			if err != nil {
				return err
			}
			scripts, err := images.Render(inventory, profile)
			if err != nil {
				return err
			}
			if err := os.MkdirAll(out, 0o750); err != nil {
				return fmt.Errorf("create %s: %w", out, err)
			}
			if err := os.WriteFile(filepath.Join(out, "plugins.sh"), scripts.Plugins, 0o600); err != nil {
				return fmt.Errorf("write plugins.sh: %w", err)
			}
			if err := os.WriteFile(filepath.Join(out, "provision.sh"), scripts.ProvisionScript, 0o600); err != nil {
				return fmt.Errorf("write provision.sh: %w", err)
			}
			if inventory.Image == nil {
				return nil
			}
			context, err := images.RenderImage(inventory, profile, platform)
			if err != nil {
				return err
			}
			dir := filepath.Join(out, "namespace")
			if err := os.MkdirAll(dir, 0o750); err != nil {
				return fmt.Errorf("create %s: %w", dir, err)
			}
			return context.Write(dir)
		},
	}
	cmd.Flags().StringVar(&inventoryPath, "inventory", "", "path to the tool inventory YAML")
	cmd.Flags().StringVar(&profile, "profile", "", "profile whose extra tools to include")
	bindPlatform(cmd, &platform)
	cmd.Flags().StringVar(&out, "out", "", "directory to write the rendered files into")
	for _, flag := range []string{"inventory", "profile", "out"} {
		_ = cmd.MarkFlagRequired(flag)
	}
	return cmd
}

func newImagesFingerprintCmd() *cobra.Command {
	var inventoryPath, profile, platform string
	cmd := &cobra.Command{
		Use:   "fingerprint",
		Short: "Print the tool fingerprint for one profile and the image fingerprint as JSON",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			inventory, err := images.Load(inventoryPath)
			if err != nil {
				return err
			}
			scripts, err := images.Render(inventory, profile)
			if err != nil {
				return err
			}
			result := struct {
				Tools string `json:"tools"`
				Image string `json:"image,omitempty"`
			}{Tools: scripts.Fingerprint()}
			if inventory.Image != nil {
				context, err := images.RenderImage(inventory, profile, platform)
				if err != nil {
					return err
				}
				result.Image = context.Fingerprint()
			}
			encoder := json.NewEncoder(cmd.OutOrStdout())
			encoder.SetIndent("", "  ")
			return encoder.Encode(result)
		},
	}
	cmd.Flags().StringVar(&inventoryPath, "inventory", "", "path to the tool inventory YAML")
	cmd.Flags().StringVar(&profile, "profile", "", "profile whose extra tools to include")
	bindPlatform(cmd, &platform)
	for _, flag := range []string{"inventory", "profile"} {
		_ = cmd.MarkFlagRequired(flag)
	}
	return cmd
}

func newImagesBuildCmd() *cobra.Command {
	var configPath, providerKind, profile, region, helperBinary string
	cmd := &cobra.Command{
		Use:   "build",
		Short: "Build one profile's Boat saved snapshot or Namespace image and print its name or digest",
		Long: `build creates a Boat saved snapshot (--provider boat) or builds and pushes a Namespace image
(--provider namespace). On Boat, it allocates a fresh sandbox, runs the inventory's provision and
plugin scripts, installs the linux cc-remote helper and pinned claude into ~/.local/bin, removes
tailscaled state and any credentials, saves cc-remote-<profile>-<inventory hash>, and prints the
snapshot name. On Namespace, it renders the profile's image context for providers.namespace.platform,
builds and pushes it with nsc build, and emits the digest receipt.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := config.Load(cmp.Or(configPath, config.DefaultPath()))
			if err != nil {
				return err
			}
			kind := providerKind
			if kind == "" {
				if cfg.Provider == boat.Name {
					kind = boat.Name
				} else {
					kind = namespace.Name
				}
			}
			targetProfile := cmp.Or(profile, cfg.Profile)
			switch kind {
			case boat.Name:
				rawProvider, err := openProvider(cfg, boat.Name)
				if err != nil {
					return err
				}
				return buildBoatSnapshot(cmd.Context(), cfg, rawProvider.(*boat.Provider), targetProfile, helperBinary, cmd.OutOrStdout(), cmd.ErrOrStderr())
			case namespace.Name:
				context, err := namespaceImage(cfg, targetProfile)
				if err != nil {
					return err
				}
				built, err := context.Build(cmd.Context(), images.NamespaceCLI{Stderr: cmd.ErrOrStderr(), Region: region}, workspace.GitToken(cfg))
				if err != nil {
					return err
				}
				return emit(cmd.OutOrStdout(), built)
			default:
				return fmt.Errorf("images build supports %s or %s, not %q", boat.Name, namespace.Name, kind)
			}
		},
	}
	cmd.Flags().StringVar(&configPath, "config", "", "config file (default $CC_REMOTE_CONFIG or ~/.config/cc-remote/config.yaml)")
	cmd.Flags().StringVar(&providerKind, "provider", "", "provider to build for: boat or namespace (default config.provider when boat, else namespace)")
	cmd.Flags().StringVar(&profile, "profile", "", "profile whose tools to bake (default config.profile)")
	cmd.Flags().StringVar(&region, "region", "", "nsc --region for the Namespace build and registry calls (default nsc's own)")
	cmd.Flags().StringVar(&helperBinary, "helper", "", "local linux/amd64 cc-remote binary to install into ~/.local/bin/cc-remote on Boat")
	return cmd
}

func buildBoatSnapshot(ctx context.Context, cfg *config.Config, provider *boat.Provider, profile, helperBinary string, out, errOut io.Writer) error {
	spec, err := cfg.ProfileNamed(profile)
	if err != nil {
		return err
	}
	inventory, err := images.Load(cfg.ScriptPath(cfg.Inventory))
	if err != nil {
		return err
	}
	inventory.Apt.Payload = nil
	scripts, err := images.Render(inventory, profile)
	if err != nil {
		return err
	}
	startScript, err := images.StartScript()
	if err != nil {
		return err
	}
	finalizeScript, err := images.FinalizeScript()
	if err != nil {
		return err
	}
	var helperBytes []byte
	if helperBinary != "" {
		if helperBytes, err = os.ReadFile(helperBinary); err != nil {
			return fmt.Errorf("read --helper %s: %w", helperBinary, err)
		}
	}
	var token string
	if inventory.PrivateSources(profile) {
		if token, err = workspace.GitToken(cfg)(ctx); err != nil {
			return err
		}
	}
	snapshot := images.SnapshotName(profile, scripts.Fingerprint())
	size := cmp.Or(spec.Machine[boat.Name].Size, "large")
	buildName := "cc-remote-build-" + profile + "-" + strings.ToLower(rand.Text()[:6])
	machine, err := provider.CreateFresh(ctx, buildName, size, map[string]string{"cc-remote.build": profile})
	if machine.ID != "" {
		defer func() { _ = provider.Destroy(context.WithoutCancel(ctx), machine.ID) }()
	}
	if err != nil {
		return err
	}

	run := func(ctx context.Context, argv []string, stdin io.Reader) error {
		res, err := provider.Exec(ctx, machine.ID, argv, stdin)
		if err != nil {
			return err
		}
		if len(res.Stderr) > 0 {
			_, _ = errOut.Write(res.Stderr)
		}
		if res.ExitCode != 0 {
			return &providers.CommandError{Command: argv[0] + " on " + machine.ID, Result: res}
		}
		return nil
	}
	if err := scripts.Provision(ctx, run, images.PhasePackages); err != nil {
		return err
	}
	if err := scripts.Provision(ctx, run, images.PhaseTools); err != nil {
		return err
	}
	if err := run(ctx, []string{"sudo", "sh", "-c", "cat > " + images.StartPath + ".tmp && chmod 0755 " + images.StartPath + ".tmp && mv -f " + images.StartPath + ".tmp " + images.StartPath}, bytes.NewReader(startScript)); err != nil {
		return fmt.Errorf("install %s: %w", images.StartPath, err)
	}
	if err := scripts.StagePlugins(ctx, run, ""); err != nil {
		return err
	}
	if err := scripts.Install(ctx, run, token, ""); err != nil {
		return err
	}
	if err := scripts.Natives(ctx, run); err != nil {
		return err
	}
	if claudePath := inventory.PinnedSystemBinary("claude"); claudePath != "" {
		if err := run(ctx, []string{"sh", "-c", `mkdir -p "$HOME/.local/bin" && ln -sfn ` + remote.Quote(claudePath) + ` "$HOME/.local/bin/claude"`}, nil); err != nil {
			return fmt.Errorf("link pinned claude: %w", err)
		}
	}
	switch {
	case len(helperBytes) > 0:
		if err := run(ctx, []string{"sh", "-c", `mkdir -p "$HOME/.local/bin" && cat > "$HOME/.local/bin/cc-remote.tmp" && chmod 0755 "$HOME/.local/bin/cc-remote.tmp" && mv -f "$HOME/.local/bin/cc-remote.tmp" "$HOME/.local/bin/cc-remote"`}, bytes.NewReader(helperBytes)); err != nil {
			return fmt.Errorf("install cc-remote helper: %w", err)
		}
	case cfg.Orca.BootstrapHelper != nil:
		session := &workspace.Session{Config: cfg, Provider: provider, Kind: boat.Name, Profile: profile, State: cfg.State(), Log: slog.Default(), Stderr: errOut, Now: time.Now, Scripts: scripts}
		if err := ensureHelper(ctx, session, machine.ID, cfg.Orca.BootstrapHelper); err != nil {
			return err
		}
		if err := run(ctx, []string{"sh", "-c", `mkdir -p "$HOME/.local/bin" && ln -sfn ` + remote.Quote(helperPath(cfg.Orca.BootstrapHelper)) + ` "$HOME/.local/bin/cc-remote"`}, nil); err != nil {
			return fmt.Errorf("link cc-remote helper: %w", err)
		}
	default:
		if ccRemotePath := inventory.PinnedSystemBinary("cc-remote"); ccRemotePath != "" {
			if err := run(ctx, []string{"sh", "-c", `mkdir -p "$HOME/.local/bin" && ln -sfn ` + remote.Quote(ccRemotePath) + ` "$HOME/.local/bin/cc-remote"`}, nil); err != nil {
				return fmt.Errorf("link cc-remote helper: %w", err)
			}
		}
	}
	if err := run(ctx, []string{"sh", "-c", `bash -s home "$HOME"`}, bytes.NewReader(finalizeScript)); err != nil {
		return fmt.Errorf("finalize snapshot home: %w", err)
	}
	if err := run(ctx, []string{"bash", "-s"}, strings.NewReader(boatSnapshotScrub)); err != nil {
		return fmt.Errorf("scrub snapshot state and credentials: %w", err)
	}
	if _, err := provider.SaveSnapshot(ctx, machine.ID, snapshot); err != nil {
		return err
	}
	_, err = fmt.Fprintln(out, snapshot)
	return err
}

func bindPlatform(cmd *cobra.Command, platform *string) {
	cmd.Flags().StringVar(platform, "platform", images.DefaultPlatform, "platform the Namespace image context targets: "+strings.Join(images.Platforms, " or ")+"; images build reads providers.namespace.platform instead")
}

func namespaceImage(cfg *config.Config, profile string) (images.Context, error) {
	if _, err := cfg.ProfileNamed(profile); err != nil {
		return images.Context{}, err
	}
	provider, err := openProvider(cfg, namespace.Name)
	if err != nil {
		return images.Context{}, err
	}
	inventory, err := images.Load(cfg.ScriptPath(cfg.Inventory))
	if err != nil {
		return images.Context{}, err
	}
	return images.RenderImage(inventory, profile, provider.Traits().Platform)
}
