package workspace

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/yasyf/cc-remote/internal/config"
	"github.com/yasyf/cc-remote/internal/remote"
)

const (
	githubOrigin = "https://github.com/"
)

var (
	refName    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]*$`)
	commitHash = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)
)

type Source struct {
	Ref    string `json:"ref"`
	Head   string `json:"head,omitempty"`
	Branch string `json:"branch,omitempty"`
}

func (s Source) Validate() error {
	if !refName.MatchString(s.Ref) || strings.Contains(s.Ref, "..") {
		return fmt.Errorf("ref %q is not a branch or tag name", s.Ref)
	}
	if s.Head == "" && s.Branch == "" {
		return nil
	}
	if !commitHash.MatchString(s.Head) {
		return fmt.Errorf("head %q is not a full commit hash", s.Head)
	}
	if !refName.MatchString(s.Branch) || strings.Contains(s.Branch, "..") {
		return fmt.Errorf("branch %q is not a branch name", s.Branch)
	}
	return nil
}

func (s Source) pinned() bool {
	return s.Head != ""
}

func CheckoutScript(root, repository string, source Source, checkout config.Checkout) string {
	filter := map[config.Checkout]string{config.Shallow: " --depth 1", config.Blobless: " --filter=blob:none"}[checkout]
	lines := append(gitCredentials(),
		"root="+remote.Quote(root),
		"ref="+remote.Quote(source.Ref),
		"at=$(date +%s)",
		`mark() { now=$(date +%s); echo "step $1 $((now - at))"; at=$now; }`,
	)
	if source.pinned() {
		return remote.Script(append(append(lines,
			"head="+remote.Quote(source.Head),
			`if [ ! -d "$root/.git" ]; then`,
			`  mkdir -p "$(dirname "$root")"`,
			`  git init --quiet "$root"`,
			`  git -C "$root" remote add origin `+remote.Quote(repository),
			"fi",
			`git "$@" -C "$root" fetch --quiet`+filter+` origin "$head" || { echo "`+remote.Prefix+`: $ref no longer offers the pinned commit $head" >&2; exit 1; }`,
			"mark fetch",
			`git -C "$root" checkout --quiet --force -B `+remote.Quote(source.Branch)+` "$head"`,
			"mark files",
		), trackDefaultBranch(filter)...)...)
	}
	return remote.Script(append(append(lines,
		`if [ ! -d "$root/.git" ]; then`,
		`  mkdir -p "$(dirname "$root")"`,
		`  git "$@" clone --quiet --no-checkout`+filter+` --branch "$ref" --single-branch `+remote.Quote(repository)+` "$root"`,
		"  mark clone",
		`  git "$@" -C "$root" checkout --quiet`,
		"else",
		`  git "$@" -C "$root" fetch --quiet --prune`+filter+` origin "$ref"`,
		"  mark fetch",
		`  git -C "$root" checkout --quiet --force -B "$ref" FETCH_HEAD`,
		"fi",
		"mark files",
		`if git -C "$root" rev-parse --quiet --verify "refs/remotes/origin/$ref" > /dev/null; then git -C "$root" branch --quiet --set-upstream-to "origin/$ref"; fi`,
	), trackDefaultBranch(filter)...)...)
}

func trackDefaultBranch(filter string) []string {
	return []string{
		`trunk="$(git "$@" -C "$root" ls-remote --symref origin HEAD | awk '$1 == "ref:" { sub("^refs/heads/", "", $2); print $2 }')"`,
		"mark ls-remote",
		`git "$@" -C "$root" fetch --quiet` + filter + ` origin "+refs/heads/$trunk:refs/remotes/origin/$trunk"`,
		"mark default-fetch",
		`git -C "$root" remote set-head origin "$trunk"`,
	}
}

func HooksScript(root, repository, ref string) string {
	return remote.Script(append(gitCredentials(),
		"root="+remote.Quote(root),
		`rm -rf "$root"`,
		`git "$@" clone --quiet --depth 1 --filter=blob:none --sparse --branch `+remote.Quote(ref)+` --single-branch `+remote.Quote(repository)+` "$root"`,
		`git "$@" -C "$root" sparse-checkout set .claude/hooks`,
	)...)
}

func gitCredentials() []string {
	return []string{
		"IFS= read -r token || token=''",
		`askpass="$(mktemp)"`,
		`trap 'rm -f "$askpass"' EXIT`,
		`printf '%s\n' '#!/bin/sh' 'case "$1" in *Username*) echo x-access-token ;; *) printf "%s\\n" "$CC_REMOTE_GIT_TOKEN" ;; esac' > "$askpass"`,
		`chmod 700 "$askpass"`,
		`if [ -n "$token" ]; then export CC_REMOTE_GIT_TOKEN="$token" GIT_ASKPASS="$askpass"; set -- -c credential.helper=; else set --; fi`,
		"export GIT_TERMINAL_PROMPT=0",
	}
}

func RefreshScript(root string, env, steps []string) string {
	lines := []string{"cd " + remote.Quote(root)}
	for _, pair := range env {
		lines = append(lines, "export "+remote.Quote(pair))
	}
	return remote.Script(append(lines, steps...)...)
}

func ForwardEnv(forwards []Forward, labels []LabelledEnv) map[string]string {
	ports := map[string]int{}
	for _, forward := range forwards {
		ports[forward.Label] = forward.Port
	}
	env := make(map[string]string, len(labels))
	for _, label := range labels {
		env[label.Env] = strconv.Itoa(ports[label.Label])
	}
	return env
}

func ExportEnv(env map[string]string) []string {
	lines := make([]string, 0, len(env))
	for _, key := range slices.Sorted(maps.Keys(env)) {
		lines = append(lines, key+"="+env[key])
	}
	return lines
}

func TokenAllowed(repository string) bool {
	return strings.HasPrefix(repository, githubOrigin)
}
