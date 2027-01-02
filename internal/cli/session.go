package cli

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/spf13/cobra"

	"github.com/yasyf/cc-remote/internal/config"
	"github.com/yasyf/cc-remote/internal/frontends/orca"
	"github.com/yasyf/cc-remote/internal/providers"
	"github.com/yasyf/cc-remote/internal/providers/boat"
	"github.com/yasyf/cc-remote/internal/providers/registry"
	"github.com/yasyf/cc-remote/internal/state"
	"github.com/yasyf/cc-remote/internal/tailnet"
	"github.com/yasyf/cc-remote/internal/workspace"
)

type selection struct {
	config   string
	provider string
	profile  string
}

func (f *selection) bind(cmd *cobra.Command) {
	cmd.Flags().StringVar(&f.config, "config", "", "config file (default $CC_REMOTE_CONFIG or ~/.config/cc-remote/config.yaml)")
	cmd.Flags().StringVar(&f.provider, "provider", "", "provider kind from the config's providers section (default config.provider)")
	cmd.Flags().StringVar(&f.profile, "profile", "", "profile from the config's profiles section (default config.profile)")
}

func (f *selection) load() (*config.Config, error) {
	path := f.config
	if path == "" {
		path = config.DefaultPath()
	}
	cfg, err := config.Load(path)
	if err != nil {
		return nil, err
	}
	if f.provider == "" {
		f.provider = cfg.Provider
	}
	if f.profile == "" {
		f.profile = cfg.Profile
	}
	return cfg, nil
}

func (f *selection) open() (*workspace.Session, error) {
	cfg, err := f.load()
	if err != nil {
		return nil, err
	}
	provider, err := openProvider(cfg, f.provider)
	if err != nil {
		return nil, err
	}
	session, err := workspace.Open(cfg, provider, f.provider, f.profile, platform(provider.Traits()))
	if err != nil {
		return nil, err
	}
	return session, nil
}

func (f *selection) openRecorded(name string) (*workspace.Session, error) {
	if err := state.ValidateName(name); err != nil {
		return nil, err
	}
	path := f.config
	if path == "" {
		path = config.DefaultPath()
	}
	cfg, err := config.Load(path)
	if err != nil {
		return nil, err
	}
	record := &workspace.Record{}
	found, err := state.Load(cfg.State().Workspace(name), record)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, fmt.Errorf("%w for %s under %s", workspace.ErrNotRecorded, name, cfg.State())
	}
	kind := cmp.Or(f.provider, record.Provider)
	profile := cmp.Or(f.profile, record.Profile)
	provider, err := openProvider(cfg, kind)
	if err != nil {
		return nil, err
	}
	return workspace.Open(cfg, provider, kind, profile, platform(provider.Traits()))
}

func (f *selection) openNamed(name string) (*workspace.Session, error) {
	cfg, err := config.Load(cmp.Or(f.config, config.DefaultPath()))
	if err != nil {
		return nil, err
	}
	record := &workspace.Record{}
	if f.provider != "" || state.ValidateName(name) != nil {
		return f.open()
	}
	if found, _ := state.Load(cfg.State().Workspace(name), record); found {
		if _, configured := cfg.Providers[record.Provider]; configured {
			f.provider = record.Provider
		}
	}
	return f.open()
}

func openProvider(cfg *config.Config, kind string) (providers.Provider, error) {
	section, err := cfg.ProviderSection(kind)
	if err != nil {
		return nil, err
	}
	host, err := registry.CurrentHost(string(cfg.State()))
	if err != nil {
		return nil, err
	}
	return registry.New(kind, host, section)
}

func platform(traits providers.Traits) workspace.Platform {
	return workspace.Platform{
		Daemon: tailnet.Daemon{Mode: tailnet.Mode(traits.TailnetMode), Supervisor: tailnet.Supervisor(traits.Supervisor)},
	}
}

func emit(out io.Writer, value any) error {
	encoder := json.NewEncoder(out)
	encoder.SetIndent("", "  ")
	return encoder.Encode(value)
}

func newCreateCmd() *cobra.Command {
	var flags selection
	var ref, connection string
	cmd := &cobra.Command{
		Use:   "create [name]",
		Short: "Create a workspace on a fresh provider machine",
		Long: `create creates a fresh provider machine, checks out the requested ref, runs the profile's prepare steps and the
bootstrap script, enrolls the machine in the tailnet when one is configured,
and prints the connection as JSON on stdout. A failed create removes what it
made, leaving the tailnet only when this attempt enrolled.

With --connection, create runs as an Orca VM recipe: the name comes from
ORCA_RECIPE_ID and ORCA_VM_INSTANCE_ID, the checkout is pinned to
ORCA_REPO_REF_HEAD on branch ORCA_REPO_BRANCH, and stdout carries Orca's
schema 2 provisioned-root result instead.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := orcaMode(connection); err != nil {
				return err
			}
			name, source := "", workspace.Source{Ref: ref}
			if len(args) == 1 {
				name = args[0]
			}
			if name == "" && connection == "" {
				return errors.New("name the workspace")
			}
			session, err := flags.open()
			if err != nil {
				return err
			}
			if connection != "" {
				if source, err = orcaSource(lookupEnv, session.Config.Repository); err != nil {
					return err
				}
				if name == "" {
					if name, err = orcaName(lookupEnv); err != nil {
						return err
					}
				}
			}
			if source.Ref == "" {
				source.Ref = session.Config.Ref
			}
			if connection == connectionServer {
				unlock, err := claimTask(session.Config.State(), name)
				if err != nil {
					return err
				}
				defer unlock()
				if err := absentTask(session.Config.State(), name); err != nil {
					return err
				}
				session.Retain = orcaRetain(session, false)
			}
			result, err := session.Create(cmd.Context(), name, source)
			if err != nil {
				return err
			}
			return emitRecipe(cmd, session, result, connection, false)
		},
	}
	flags.bind(cmd)
	cmd.Flags().StringVar(&ref, "ref", "", "branch or tag to check out (default config.ref)")
	bindConnection(cmd, &connection)
	return cmd
}

func bindConnection(cmd *cobra.Command, connection *string) {
	cmd.Flags().StringVar(connection, "connection", "", "run as an Orca VM recipe over this connection (ssh or server)")
}

func emitRecipe(cmd *cobra.Command, session *workspace.Session, result *workspace.Result, connection string, resumed bool) error {
	switch connection {
	case "":
		return emit(cmd.OutOrStdout(), result)
	case connectionServer:
		pairing, err := orcaServe(cmd.Context(), session, result, resumed)
		if err != nil {
			return err
		}
		return emit(cmd.OutOrStdout(), orcaServerResultOf(result, pairing))
	}
	if result.SSH == nil {
		return fmt.Errorf("%s on %s has no SSH access for an Orca ssh recipe; its recipe connects with --connection server", result.Name, result.Provider)
	}
	return emit(cmd.OutOrStdout(), orcaResultOf(result))
}

func orcaTarget(cmd *cobra.Command, args []string, connection string) (string, error) {
	if err := orcaMode(connection); err != nil {
		return "", err
	}
	if len(args) == 1 {
		return args[0], nil
	}
	if connection == "" {
		return "", errors.New("name the workspace")
	}
	return orcaResource(cmd.InOrStdin())
}

func newResumeCmd() *cobra.Command {
	var flags selection
	var connection string
	cmd := &cobra.Command{
		Use:   "resume [name|machine]",
		Short: "Wake a workspace or resume a Boat machine and print its connection or state",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name, err := orcaTarget(cmd, args, connection)
			if err != nil {
				return err
			}
			if connection == "" && boat.IsSandboxID(name) {
				return resumeMachine(cmd.Context(), flags, name, cmd.OutOrStdout())
			}
			session, err := flags.openNamed(name)
			if err != nil {
				return err
			}
			if connection == connectionServer {
				unlock, err := claimTask(session.Config.State(), name)
				if err != nil {
					return err
				}
				defer unlock()
				if _, err := loadTask(session.Config.State(), name); err != nil {
					return err
				}
				session.Retain = orcaRetain(session, true)
			}
			result, err := session.Resume(cmd.Context(), name)
			if err != nil {
				return err
			}
			return emitRecipe(cmd, session, result, connection, true)
		},
	}
	flags.bind(cmd)
	bindConnection(cmd, &connection)
	return cmd
}

func newSuspendCmd() *cobra.Command {
	var flags selection
	var connection string
	cmd := &cobra.Command{
		Use:   "suspend [name|machine]",
		Short: "Stop a workspace's compute or suspend a Boat machine",
		Long: `suspend stops a workspace's compute while keeping its storage and tailnet node until resume
starts it again. Given a Boat sandbox id (bx_...), suspend stops and snapshots the machine directly
through the Boat API and prints one JSON line with the machine id and state. Sprites has no stop verb,
so suspend stops every service on a sprite and waits up to two minutes for it to pause, which it does
once no session, request, or connection holds it; an open cc-remote orca forward holds it, so
cc-remote orca stop closes that forward first.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name, err := orcaTarget(cmd, args, connection)
			if err != nil {
				return err
			}
			if connection == "" && boat.IsSandboxID(name) {
				return suspendMachine(cmd.Context(), flags, name, cmd.OutOrStdout())
			}
			session, err := flags.openNamed(name)
			if err != nil {
				return err
			}
			return session.Suspend(cmd.Context(), name)
		},
	}
	flags.bind(cmd)
	bindConnection(cmd, &connection)
	return cmd
}

type machineState struct {
	Machine string          `json:"machine"`
	State   providers.State `json:"state"`
}

func openBoatMachineProvider(flags selection, verb string) (*boat.Provider, error) {
	cfg, err := flags.load()
	if err != nil {
		return nil, err
	}
	kind := cmp.Or(flags.provider, cfg.Provider)
	if kind != boat.Name {
		return nil, fmt.Errorf("%s <machine> is only supported on the %s provider, not %s", verb, boat.Name, kind)
	}
	provider, err := openProvider(cfg, kind)
	if err != nil {
		return nil, err
	}
	boatProvider, ok := provider.(*boat.Provider)
	if !ok {
		return nil, fmt.Errorf("%s <machine> is only supported on the %s provider", verb, boat.Name)
	}
	return boatProvider, nil
}

func suspendMachine(ctx context.Context, flags selection, machine string, out io.Writer) error {
	provider, err := openBoatMachineProvider(flags, "suspend")
	if err != nil {
		return err
	}
	return runSuspendMachine(ctx, provider, machine, out)
}

func resumeMachine(ctx context.Context, flags selection, machine string, out io.Writer) error {
	provider, err := openBoatMachineProvider(flags, "resume")
	if err != nil {
		return err
	}
	return runResumeMachine(ctx, provider, machine, out)
}

func runSuspendMachine(ctx context.Context, provider providers.Provider, machine string, out io.Writer) error {
	if err := provider.Suspend(ctx, machine); err != nil {
		return err
	}
	got, err := provider.Get(ctx, machine)
	if err != nil {
		return err
	}
	return json.NewEncoder(out).Encode(machineState{Machine: got.ID, State: got.State})
}

func runResumeMachine(ctx context.Context, provider providers.Provider, machine string, out io.Writer) error {
	if err := provider.Wake(ctx, machine); err != nil {
		return err
	}
	got, err := provider.Get(ctx, machine)
	if err != nil {
		return err
	}
	return json.NewEncoder(out).Encode(machineState{Machine: got.ID, State: got.State})
}

func newDestroyCmd(runner orca.Runner) *cobra.Command {
	var flags selection
	var connection string
	cmd := &cobra.Command{
		Use:   "destroy [name]",
		Short: "Close its Orca forward and environment, leave the tailnet, destroy the machine, and remove its workspace record",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name, err := orcaTarget(cmd, args, connection)
			if err != nil {
				return err
			}
			session, err := flags.openNamed(name)
			if err != nil {
				return err
			}
			return destroyWorkspace(cmd.Context(), session, orca.NewClient(runner), name)
		},
	}
	flags.bind(cmd)
	bindConnection(cmd, &connection)
	return cmd
}

func destroyWorkspace(ctx context.Context, session *workspace.Session, client orca.Client, name string) error {
	if err := disconnect(ctx, session.Config.State(), client, name); err != nil {
		return err
	}
	return session.Destroy(ctx, name)
}

type extended struct {
	Name     string    `json:"name"`
	Machine  string    `json:"machine"`
	Deadline time.Time `json:"deadline"`
}

func newExtendCmd() *cobra.Command {
	var flags selection
	var by time.Duration
	cmd := &cobra.Command{
		Use:   "extend <name>",
		Short: "Extend a workspace's finite provider lifetime and print the deadline the provider answered",
		Long: `extend asks the provider to let the workspace's instance live --by longer and prints the actual
deadline the provider returned, which policy may clamp. Only providers with a finite instance lifetime,
like namespace, support it; nothing renews it again on its own.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			session, err := flags.openNamed(args[0])
			if err != nil {
				return err
			}
			record, err := session.Extend(cmd.Context(), args[0], by)
			if err != nil {
				return err
			}
			return emit(cmd.OutOrStdout(), extended{Name: record.Name, Machine: record.Machine, Deadline: record.RecordedDeadline()})
		},
	}
	flags.bind(cmd)
	cmd.Flags().DurationVar(&by, "by", 0, "how much longer the instance may live, like 2h")
	_ = cmd.MarkFlagRequired("by")
	return cmd
}

func newStatusCmd() *cobra.Command {
	var flags selection
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Print recorded workspaces as JSON, with the overflow provider's unless --provider names one",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			explicit := flags.provider != ""
			session, err := flags.open()
			if err != nil {
				return err
			}
			status, err := session.Status()
			if err != nil {
				return err
			}
			if !explicit && session.Config.Overflow != "" {
				overflow, err := openOverflow(session)
				if err != nil {
					return err
				}
				more, err := overflow.Status()
				if err != nil {
					return err
				}
				status.Workspaces = append(status.Workspaces, more.Workspaces...)
			}
			return emit(cmd.OutOrStdout(), status)
		},
	}
	flags.bind(cmd)
	return cmd
}

func newVerifyCmd() *cobra.Command {
	var flags selection
	cmd := &cobra.Command{
		Use:   "verify",
		Short: "Check the config, state dir, provider login, git token and tailnet client without creating anything",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			session, err := flags.open()
			if err != nil {
				return err
			}
			checks := session.Verify(cmd.Context())
			if err := emit(cmd.OutOrStdout(), checks); err != nil {
				return err
			}
			for name, verdict := range checks {
				if verdict != "ok" {
					return fmt.Errorf("%s: %s", name, verdict)
				}
			}
			return nil
		},
	}
	flags.bind(cmd)
	return cmd
}
