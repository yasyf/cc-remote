package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/yasyf/cc-remote/internal/frontends/orca"
	"github.com/yasyf/cc-remote/internal/providers"
	"github.com/yasyf/cc-remote/internal/workspace"
)

const (
	attachViaRex   = "rex"
	attachViaOrca  = "orca"
	rexDownloadURL = "https://www.superlogical.com/rex/download"
)

type attachChoice struct {
	surface string
	reason  string
}

type attachResult struct {
	Workspace     string `json:"workspace"`
	Surface       string `json:"surface"`
	Reason        string `json:"reason"`
	ProjectRoot   string `json:"projectRoot"`
	Address       string `json:"address,omitempty"`
	SessionID     string `json:"sessionId,omitempty"`
	Environment   string `json:"environment,omitempty"`
	EnvironmentID string `json:"environmentId,omitempty"`
	RuntimeID     string `json:"runtimeId,omitempty"`
	RepoID        string `json:"repoId,omitempty"`
	Existing      bool   `json:"existing,omitempty"`
	AlreadyPaired bool   `json:"alreadyPaired,omitempty"`
}

type rexClient struct {
	lookPath func(string) (string, error)
	runner   providers.Runner
}

type rexHostList struct {
	Hosts []rexHost `json:"hosts"`
}

type rexHost struct {
	Host struct {
		Label string `json:"label"`
	} `json:"host"`
}

type rexSessionList struct {
	Sessions []rexSession `json:"sessions"`
}

type rexSession struct {
	ID    string `json:"session_id"`
	Label string `json:"label"`
}

type rexCreatedSession struct {
	ID string `json:"session_id"`
}

func newAttachCmd(runner orca.Runner) *cobra.Command {
	var flags selection
	var via string
	rex := rexClient{lookPath: exec.LookPath, runner: providers.OSRunner{}}
	cmd := &cobra.Command{
		Use:   "attach <workspace>",
		Short: "Open a recorded workspace in Rex or Orca without starting a worker",
		Long: `attach opens a workspace already recorded in cc-remote's state for interactive work, starting no worker and
sending no prompt. Without --via, surface selection follows the calling environment: Rex when REX_BLOCK is set,
Orca when ORCA_TERMINAL_HANDLE is set, and Rex otherwise.

On Rex, attach wakes the machine so its SSH fragment carries fresh connection details, registers the host with
rex hosts add when it is not yet listed, and opens a session labelled after the workspace in its checkout
directory unless one already exists. On Orca, attach reuses an existing paired environment when present, or
starts the Orca runtime, forwards its port, pairs the environment, and adds the checkout as an Orca repo.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			choice, err := selectAttachSurface(via, os.Getenv)
			if err != nil {
				return err
			}
			name := args[0]
			if choice.surface == attachViaRex {
				if _, err := rex.binary(); err != nil {
					return err
				}
			}
			session, err := flags.openRecorded(name)
			if err != nil {
				return err
			}
			result, err := runAttach(cmd.Context(), session, choice, name, rex, runner, orcaRuntime)
			if err != nil {
				return err
			}
			return emit(cmd.OutOrStdout(), result)
		},
	}
	flags.bind(cmd)
	cmd.Flags().StringVar(&via, "via", "", "attach surface: rex or orca (default REX_BLOCK -> rex, ORCA_TERMINAL_HANDLE -> orca, else rex)")
	return cmd
}

func selectAttachSurface(via string, getenv func(string) string) (attachChoice, error) {
	switch via {
	case attachViaRex:
		return attachChoice{surface: attachViaRex, reason: "--via rex"}, nil
	case attachViaOrca:
		return attachChoice{surface: attachViaOrca, reason: "--via orca"}, nil
	case "":
	default:
		return attachChoice{}, fmt.Errorf("--via %q: expected %s or %s", via, attachViaRex, attachViaOrca)
	}
	if getenv("REX_BLOCK") != "" {
		return attachChoice{surface: attachViaRex, reason: "REX_BLOCK is set"}, nil
	}
	if getenv("ORCA_TERMINAL_HANDLE") != "" {
		return attachChoice{surface: attachViaOrca, reason: "ORCA_TERMINAL_HANDLE is set"}, nil
	}
	return attachChoice{surface: attachViaRex, reason: "default"}, nil
}

func runAttach(
	ctx context.Context,
	session *workspace.Session,
	choice attachChoice,
	name string,
	rex rexClient,
	runner orca.Runner,
	loadRuntime func(*workspace.Session) (orca.Runtime, error),
) (attachResult, error) {
	switch choice.surface {
	case attachViaRex:
		return attachRex(ctx, session, choice, name, rex)
	case attachViaOrca:
		ctx, cancel := launchContext(ctx, os.Getppid)
		defer cancel()
		task, alreadyPaired, err := attachOrca(ctx, session, runner, loadRuntime, name)
		if cause := context.Cause(ctx); err != nil && (errors.Is(cause, errOrphaned) || errors.Is(cause, errLaunchDeadline)) {
			return attachResult{}, errors.Join(cause, err)
		}
		if err != nil {
			return attachResult{}, err
		}
		return attachResult{
			Workspace:     name,
			Surface:       choice.surface,
			Reason:        choice.reason,
			ProjectRoot:   task.ProjectRoot,
			Environment:   task.Environment,
			EnvironmentID: task.EnvironmentID,
			RuntimeID:     task.RuntimeID,
			RepoID:        task.RepoID,
			AlreadyPaired: alreadyPaired,
		}, nil
	}
	panic(fmt.Sprintf("attach surface %q", choice.surface))
}

func attachRex(ctx context.Context, session *workspace.Session, choice attachChoice, name string, rex rexClient) (attachResult, error) {
	bin, err := rex.binary()
	if err != nil {
		return attachResult{}, err
	}
	resumed, err := session.Resume(ctx, name)
	if err != nil {
		return attachResult{}, err
	}
	if resumed.SSH == nil {
		return attachResult{}, fmt.Errorf("workspace %s (%s) has no SSH access for rex; use --via orca", name, resumed.Provider)
	}
	sessionID, existing, err := rex.ensureSession(ctx, bin, name, resumed.ProjectRoot)
	if err != nil {
		return attachResult{}, err
	}
	return attachResult{
		Workspace:   name,
		Surface:     choice.surface,
		Reason:      choice.reason,
		ProjectRoot: resumed.ProjectRoot,
		Address:     rexAddress(name),
		SessionID:   sessionID,
		Existing:    existing,
	}, nil
}

func attachOrca(
	ctx context.Context,
	session *workspace.Session,
	runner orca.Runner,
	loadRuntime func(*workspace.Session) (orca.Runtime, error),
	name string,
) (*orcaTask, bool, error) {
	dir := session.Config.State()
	unlock, err := claimTask(dir, name)
	if err != nil {
		return nil, false, err
	}
	defer unlock()
	if _, err := session.Recorded(name); err != nil {
		return nil, false, err
	}
	client := orca.NewClient(runner)
	task, err := loadTask(dir, name)
	switch {
	case err == nil && !task.Stopped && task.EnvironmentID != "":
		environments, err := client.Environments(ctx)
		if err != nil {
			return nil, false, err
		}
		if slices.ContainsFunc(environments, func(env orca.Environment) bool {
			return env.ID == task.EnvironmentID && env.Name == task.Environment
		}) {
			return task, true, nil
		}
	case err != nil && !errors.Is(err, errNoTask):
		return nil, false, err
	}
	runtime, err := loadRuntime(session)
	if err != nil {
		return nil, false, err
	}
	launch := orcaLaunch{existing: true, noWorker: true}
	opening, err := launch.opening(dir, name, runtime)
	if err != nil {
		return nil, false, err
	}
	task, err = launch.prime(ctx, session, runner, runtime, name, opening, nil, nil)
	if err != nil {
		return nil, false, err
	}
	return task, false, nil
}

func rexAddress(name string) string {
	return "ssh://" + name
}

func (r rexClient) binary() (string, error) {
	bin, err := r.lookPath("rex")
	if err != nil {
		return "", fmt.Errorf("rex not found on PATH; install Rex from %s: %w", rexDownloadURL, err)
	}
	return bin, nil
}

func (r rexClient) ensureSession(ctx context.Context, bin, name, projectRoot string) (string, bool, error) {
	listed, err := providers.Output(ctx, r.runner, providers.Command{Name: bin, Args: []string{"hosts", "list", "--json"}})
	if err != nil {
		return "", false, fmt.Errorf("list rex hosts: %w", err)
	}
	var hosts rexHostList
	if err := json.Unmarshal(listed, &hosts); err != nil {
		return "", false, fmt.Errorf("parse rex hosts list: %w", err)
	}
	hasHost := slices.ContainsFunc(hosts.Hosts, func(host rexHost) bool {
		return strings.EqualFold(host.Host.Label, name)
	})
	if !hasHost {
		if _, err := providers.Output(ctx, r.runner, providers.Command{Name: bin, Args: []string{"hosts", "add", name, rexAddress(name)}}); err != nil {
			return "", false, fmt.Errorf("add rex host %s: %w", name, err)
		}
	}
	listedSessions, err := providers.Output(ctx, r.runner, providers.Command{Name: bin, Args: []string{"-S", name, "ls", "--json"}})
	if err != nil {
		return "", false, fmt.Errorf("list rex sessions on %s: %w", name, err)
	}
	var sessions rexSessionList
	if err := json.Unmarshal(listedSessions, &sessions); err != nil {
		return "", false, fmt.Errorf("parse rex sessions on %s: %w", name, err)
	}
	for _, session := range sessions.Sessions {
		if session.Label == name {
			if session.ID == "" {
				return "", false, fmt.Errorf("rex session %s on %s has no session_id", name, name)
			}
			return session.ID, true, nil
		}
	}
	createdOut, err := providers.Output(ctx, r.runner, providers.Command{Name: bin, Args: []string{"-S", name, "new", name, "-c", projectRoot, "--json"}})
	if err != nil {
		return "", false, fmt.Errorf("create rex session on %s: %w", name, err)
	}
	var created rexCreatedSession
	if err := json.Unmarshal(createdOut, &created); err != nil {
		return "", false, fmt.Errorf("parse rex new session on %s: %w", name, err)
	}
	if created.ID == "" {
		return "", false, fmt.Errorf("rex new on %s returned no session_id", name)
	}
	return created.ID, false, nil
}
