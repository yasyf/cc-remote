package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/yasyf/cc-remote/internal/config"
	"github.com/yasyf/cc-remote/internal/frontends/orca"
	"github.com/yasyf/cc-remote/internal/providers"
	"github.com/yasyf/cc-remote/internal/state"
)

type pushed struct {
	Machine string            `json:"machine"`
	Expires *time.Time        `json:"expires,omitempty"`
	Missing map[string]string `json:"missing,omitempty"`
}

type grantSpec struct {
	URL   string
	Grant []byte
	Repo  string
}

func (g *grantSpec) clear() {
	if g != nil {
		clear(g.Grant)
	}
}

func newKeysCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "keys", Short: "Hand a machine the keys its commands read"}
	cmd.AddCommand(newKeysPushCmd())
	return cmd
}

func newKeysPushCmd() *cobra.Command {
	var flags selection
	var only []string
	var grantURL, grantFile string
	cmd := &cobra.Command{
		Use:   "push <machine>",
		Short: "Capture every orca.keys key on this machine and write them to the remote machine's memory for its steps",
		Long: `push runs each orca.keys command here, as a launch captures it, and writes what the commands
print to /dev/shm/cc-remote on the machine, never to its disk: the exports every step sources before its
command, the AWS session and the GitHub App token. A key whose command fails is left out and named under
"missing" with why, and the rest are pushed, so one failing command never keeps a machine from starting;
only the Claude key the machine's agent signs in with refuses the push. A failing command never replaces
what an earlier push wrote: a missing AWS session or GitHub App token leaves the earlier one, and with any
key missing the exports are written only to a machine that has none yet for the same keys, so a failing
command never takes a working key off a running machine. It prints JSON naming the machine and, when a key
expires, the earliest expiry, so the caller pushes again before then; a second push replaces the first.
--only pushes just the named orca.keys, so a machine that runs one build gets only what the build reads.
With --credential-url and --credential-grant-file, push skips minting AWS and GitHub credentials locally
and installs self-refreshing AWS credential_process, git credential helper, and gh wrapper hooks under
/dev/shm/cc-remote backed by that credential service.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			grant, err := readGrant(cmd, grantURL, grantFile)
			if err != nil {
				return err
			}
			defer grant.clear()
			cfg, err := flags.load()
			if err != nil {
				return err
			}
			if grant != nil {
				grant.Repo = githubRepo(cfg.Repository)
			}
			provider, err := openProvider(cfg, flags.provider)
			if err != nil {
				return err
			}
			launcher, err := captureAuthor(cmd.Context())
			if err != nil {
				return err
			}
			keys, err := onlyKeys(cfg.Orca.Keys, only)
			if err != nil {
				return err
			}
			expires, missing, err := pushKeys(cmd.Context(), provider, cfg.State(), keys, launcher, args[0], grant)
			if err != nil {
				return err
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(pushed{Machine: args[0], Expires: expires, Missing: missing})
		},
	}
	flags.bind(cmd)
	cmd.Flags().StringSliceVar(&only, "only", nil, "push only these orca.keys, such as github,aws (default every key)")
	cmd.Flags().StringVar(&grantURL, "credential-url", "", "HTTPS credential service URL the machine calls for AWS and GitHub credentials")
	cmd.Flags().StringVar(&grantFile, "credential-grant-file", "", "file holding the signed credential grant, or - for stdin")
	return cmd
}

func readGrant(cmd *cobra.Command, rawURL, path string) (*grantSpec, error) {
	if rawURL == "" && path == "" {
		return nil, nil
	}
	if rawURL == "" || path == "" {
		return nil, errors.New("--credential-url and --credential-grant-file must be passed together")
	}
	if strings.ContainsAny(rawURL, " \t\r\n") {
		return nil, fmt.Errorf("--credential-url %q must be an https URL without whitespace", rawURL)
	}
	parsed, err := url.Parse(rawURL)
	if err != nil || parsed.Scheme != "https" || parsed.Hostname() == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return nil, fmt.Errorf("--credential-url %q must be an https URL without userinfo, query or fragment", rawURL)
	}
	var raw []byte
	if path == "-" {
		raw, err = io.ReadAll(cmd.InOrStdin())
	} else {
		raw, err = os.ReadFile(path)
	}
	if err != nil {
		return nil, fmt.Errorf("read credential grant: %w", err)
	}
	defer clear(raw)
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("the credential grant in %s is empty", path)
	}
	for _, b := range trimmed {
		if b <= 0x20 || b >= 0x7f {
			return nil, fmt.Errorf("the credential grant in %s must be a single bearer token without whitespace or control characters", path)
		}
	}
	return &grantSpec{
		URL:   strings.TrimRight(rawURL, "/"),
		Grant: bytes.Clone(trimmed),
	}, nil
}

func githubRepo(repository string) string {
	parsed, err := url.Parse(strings.TrimSpace(repository))
	if err != nil || !strings.EqualFold(parsed.Scheme, "https") || !strings.EqualFold(parsed.Hostname(), "github.com") {
		return ""
	}
	trimmed := strings.Trim(parsed.Path, "/")
	owner, rest, ok := strings.Cut(trimmed, "/")
	if !ok {
		return ""
	}
	name, _, _ := strings.Cut(rest, "/")
	name = strings.TrimSuffix(name, ".git")
	if owner == "" || name == "" {
		return ""
	}
	return owner + "/" + name
}

func onlyKeys(keys map[string][]string, only []string) (map[string][]string, error) {
	if len(only) == 0 {
		return keys, nil
	}
	picked := make(map[string][]string, len(only))
	for _, name := range only {
		command, ok := keys[name]
		if !ok {
			return nil, fmt.Errorf("orca.keys has no %s", name)
		}
		picked[name] = command
	}
	return picked, nil
}

func pushKeys(ctx context.Context, provider providers.Provider, dir state.Dir, keys map[string][]string, launcher author, machine string, grant *grantSpec) (*time.Time, map[string]string, error) {
	agent := orca.Agent{Kind: orca.AgentClaude}
	capture := keys
	if grant != nil {
		capture = make(map[string][]string, len(keys))
		for name, command := range keys {
			if name == config.KeyAWS || name == config.KeyGitHub || name == config.KeyGitHubApp {
				continue
			}
			capture[name] = command
		}
	}
	missing := map[string]string{}
	captured, err := captureEach(ctx, dir, capture, agent, func(name string, err error) error {
		if name == agent.KeyProvider() {
			return err
		}
		missing[name] = err.Error()
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	defer captured.clear()
	var expires *time.Time
	earliest := func(at time.Time) {
		if expires == nil || at.Before(*expires) {
			expires = &at
		}
	}
	if grant != nil {
		payload, err := json.Marshal(struct {
			URL   string `json:"url"`
			Grant string `json:"grant"`
			Repo  string `json:"repo,omitempty"`
		}{
			URL:   grant.URL,
			Grant: string(grant.Grant),
			Repo:  grant.Repo,
		})
		if err != nil {
			return nil, nil, err
		}
		defer clear(payload)
		if err := pushScript(ctx, provider, machine, orca.GrantScript, payload); err != nil {
			return nil, nil, fmt.Errorf("credential service: %w", err)
		}
	} else {
		if len(captured.aws) > 0 {
			var session struct{ Expiration time.Time }
			if err := json.Unmarshal(captured.aws, &session); err != nil {
				return nil, nil, err
			}
			earliest(session.Expiration)
			if err := pushScript(ctx, provider, machine, orca.AWSConfigScript, captured.aws); err != nil {
				return nil, nil, fmt.Errorf("aws session: %w", err)
			}
		}
		if command, ok := capture[config.KeyGitHubApp]; ok {
			token, at, err := captureAppJSON(ctx, dir, command)
			defer clear(token)
			if err != nil {
				missing[config.KeyGitHubApp] = "github_app " + err.Error()
			} else {
				if err := pushScript(ctx, provider, machine, orca.GitHubAppScript, token); err != nil {
					return nil, nil, fmt.Errorf("github app token: %w", err)
				}
				earliest(at)
			}
		}
	}
	_, aws := capture[config.KeyAWS]
	exports := agent.KeysEnv(orca.Keys{
		Key: captured.key, Judge: captured.judge, TypeSafe: captured.typesafe, GitHub: captured.github,
		Name: []byte(launcher.name), Email: []byte(launcher.email), Trunk: captured.trunk, Gemini: captured.gemini,
		Env: captured.env, GitHubApp: len(captured.githubApp) > 0, AWS: aws, Grant: grant != nil,
	})
	headerNames := slices.Sorted(maps.Keys(capture))
	if grant != nil {
		headerNames = append(headerNames, "credential-service")
	}
	header := orca.KeysHeader(headerNames)
	env := append([]byte(header+"\n"), exports...)
	clear(exports)
	defer clear(env)
	script := orca.KeysScript
	if len(missing) == 0 {
		missing = nil
	} else {
		script = orca.KeptKeysScript(header)
	}
	return expires, missing, pushScript(ctx, provider, machine, script, env)
}

// captureAppJSON runs the github_app command and reads the expiry from the token JSON it prints.
func captureAppJSON(ctx context.Context, dir state.Dir, command []string) ([]byte, time.Time, error) {
	token, err := captureKey(ctx, dir, command)
	if err != nil {
		return nil, time.Time{}, err
	}
	var app struct {
		ExpiresAt time.Time `json:"expires_at"`
	}
	if err := json.Unmarshal(token, &app); err != nil {
		clear(token)
		return nil, time.Time{}, fmt.Errorf("command must print the token JSON with its expires_at: %w", err)
	}
	return token, app.ExpiresAt, nil
}

func pushScript(ctx context.Context, provider providers.Provider, machine, script string, stdin []byte) error {
	return pushExec(ctx, provider, machine, []string{"sh", "-c", script}, bytes.NewReader(stdin))
}

func pushExec(ctx context.Context, provider providers.Provider, machine string, argv []string, stdin io.Reader) error {
	result, err := provider.Exec(ctx, machine, argv, stdin)
	if err == nil && result.ExitCode != 0 {
		err = &providers.CommandError{Command: argv[0] + " on " + machine, Result: result}
	}
	return err
}
