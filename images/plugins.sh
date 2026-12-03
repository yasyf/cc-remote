#!/bin/bash

set -euo pipefail

phase="${1:?usage: plugins.sh install [PAYLOAD_DIR]|natives|publish STAMP|ready STAMP|configure|verify}"

state_dir="$HOME/.cc-remote"
share_dir="$HOME/.local/share/cc-remote"
tool_dir="$share_dir/tools"
marketplace_dir="$share_dir/marketplaces"
bin_dir="$HOME/.local/bin"
system_tool_dir=/opt/cc-remote/tools
system_bin_dir=/usr/local/bin
root_cache_dir=/var/lib/cc-remote/cache
{{- with .Closure}}
closure_root=/opt/cc-remote/closure
{{- end}}
tmp_dir="$(mktemp -d)"
trap 'status=$?; drain_artifacts || status=$?; rm -rf "$tmp_dir"; exit "$status"' EXIT
export PATH="$bin_dir:$PATH"

{{template "artifacts.sh"}}
{{- if wrapped .Tools}}

install_wrapper() {
  local staged
  staged="$(mktemp "$1.XXXXXX")"
  printf '%s' "$2" > "$staged"
  chmod 0755 "$staged"
  mv -fT "$staged" "$1"
}

verify_wrapper() {
  if [ -L "$1" ] || [ ! -f "$1" ] || [ ! -x "$1" ]; then
    echo "cc-remote: $1 is not an executable wrapper script" >&2
    exit 1
  fi
}
{{- end}}
shq() {
  printf "'%s'" "${1//\'/\'\\\'\'}"
}

require_env() {
  if [ -z "${!1:-}" ]; then
    echo "plugins: configure needs $1 in its environment" >&2
    exit 1
  fi
}

claude_json() {
  local output
  output="$(claude "$@")" || exit
  if ! jq -se 'length == 1' <<< "$output" > /dev/null; then
    echo "plugins: claude $* did not print exactly one JSON document" >&2
    exit 1
  fi
  printf '%s\n' "$output"
}

plugin_path() {
  jq -er --arg id "$2" '.[] | select(.id == $id and .scope == "user") | .installPath' <<< "$1"
}

pinned_blob() {
  local dir="$1" ref="$2" path="$3" rows mode oid target
  rows="$(GIT_LITERAL_PATHSPECS=1 git -C "$dir" ls-tree "$ref" -- "$path")" || { echo "cc-remote: cannot list $path at $ref in $dir" >&2; exit 1; }
  read -r mode _ oid _ <<< "$rows"
  if [ "$mode" = 120000 ]; then
    target="$(git -C "$dir" cat-file blob "$oid")" || { echo "cc-remote: cannot read the link $path at $ref in $dir" >&2; exit 1; }
    case "$target" in
      "" | /* | */ | . | .. | */. | */..) return 1 ;;
    esac
    rows="$(GIT_LITERAL_PATHSPECS=1 git -C "$dir" ls-tree "$ref" -- "${path%/*}/$target")" || { echo "cc-remote: cannot list ${path%/*}/$target at $ref in $dir" >&2; exit 1; }
    read -r mode _ oid _ <<< "$rows"
  fi
  case "$mode" in
    100644 | 100755) printf '%s %s\n' "$mode" "$oid" ;;
    *) return 1 ;;
  esac
}

pinned_bin() {
  local root="$1" id="$2" bin="$3" ref="$4" dir source launcher descriptor installed
  dir="$marketplace_dir/${id#*@}"
  source="$(git -C "$dir" cat-file blob "$ref:.claude-plugin/marketplace.json" | jq -er --arg name "${id%@*}" '.plugins[] | select(.name == $name) | .source | select(type == "string")')" \
    || { echo "cc-remote: plugin $id has no source in the marketplace manifest at $ref" >&2; exit 1; }
  if ! launcher="$(pinned_blob "$dir" "$ref" "$source/$bin")"; then
    echo "cc-remote: plugin $id $bin is not a committed file at $ref" >&2
    exit 1
  fi
  git -C "$dir" cat-file blob "${launcher#* }" > "$tmp_dir/launcher" \
    || { echo "cc-remote: cannot read the committed $bin of plugin $id at $ref" >&2; exit 1; }
  binrun_launcher "$tmp_dir/launcher" "$bin" || return 1
  if ! descriptor="$(pinned_blob "$dir" "$ref" "$source/$bin.binrun")"; then
    echo "cc-remote: plugin $id $bin.binrun is not a committed file at $ref" >&2
    exit 1
  fi
  if [ ! -f "$root/$bin" ] || [ ! -f "$root/$bin.binrun" ]; then
    echo "cc-remote: plugin $id $bin differs from its pinned launcher or descriptor" >&2
    exit 1
  fi
  installed="$(git -C "$dir" hash-object --no-filters "$root/$bin")" \
    || { echo "cc-remote: cannot hash the installed $bin of plugin $id" >&2; exit 1; }
  if [ "$launcher" != "100755 $installed" ]; then
    echo "cc-remote: plugin $id $bin differs from its pinned launcher or descriptor" >&2
    exit 1
  fi
  installed="$(git -C "$dir" hash-object --no-filters "$root/$bin.binrun")" \
    || { echo "cc-remote: cannot hash the installed $bin.binrun of plugin $id" >&2; exit 1; }
  if [ "$descriptor" != "${descriptor% *} $installed" ]; then
    echo "cc-remote: plugin $id $bin differs from its pinned launcher or descriptor" >&2
    exit 1
  fi
  binrun_entry "$root/$bin.binrun" > /dev/null
}

verify_plugin_bin() {
  local id="$1" bin="$2" ref="$3" root
  root="$(plugin_path "$4" "$id")"
  if [ ! -x "$root/$bin" ]; then
    echo "cc-remote: plugin $id has no executable $bin" >&2
    exit 1
  fi
  if [ -n "$ref" ] && [ "${id%@*}" != captain-hook ] && pinned_bin "$root" "$id" "$bin" "$ref"; then
    return
  fi
  "$root/$bin" --version > /dev/null
}

native_home() {
  if [ -n "${DAEMONKIT_HOME:-}" ]; then
    echo "cc-remote: natives need DAEMONKIT_HOME unset so daemonkit caches under $HOME" >&2
    exit 1
  fi
  if [ "$(getent passwd "$(id -un)" | cut -d: -f6)" != "$HOME" ]; then
    echo "cc-remote: natives need the passwd home of $(id -un) to be $HOME" >&2
    exit 1
  fi
}

prepare_runner() {
  local launcher="$1" text dir asset stage
  local -a pin
  text="$(runner_pin "$launcher")" || exit
  mapfile -t pin <<< "$text"
  dir="$HOME/.daemonkit/binrun/${pin[1]}"
  stage="$(mktemp -d "$tmp_dir/runner.XXXXXX")" || { echo "cc-remote: cannot stage the binrun runner" >&2; exit 1; }
  asset="binrun_${pin[1]#v}_linux_$(runner_arch).tar.gz"
  fetch "https://github.com/${pin[0]}/releases/download/${pin[1]}/$asset" "$stage/$asset" sha256 "${pin[2]}"
  if [ "$(tar -tvzf "$stage/$asset" binrun 2> /dev/null | cut -c1 | tr -d '\n')" != - ]; then
    echo "cc-remote: binrun in $asset is not one regular archive member" >&2
    exit 1
  fi
  tar -xzf "$stage/$asset" -C "$stage" binrun || { echo "cc-remote: cannot extract binrun from $asset" >&2; exit 1; }
  if [ ! -f "$stage/binrun" ] || [ -L "$stage/binrun" ]; then
    echo "cc-remote: binrun in $asset is not a regular file" >&2
    exit 1
  fi
  if [ -e "$dir" ] || [ -L "$dir" ]; then
    if ! runner_tree "$dir" || ! cmp -s "$stage/binrun" "$dir/binrun"; then
      echo "cc-remote: $dir is not the binrun ${pin[1]} release" >&2
      exit 1
    fi
  else
    mkdir -p "$dir" || { echo "cc-remote: cannot create $dir" >&2; exit 1; }
    install -m 0755 "$stage/binrun" "$dir/binrun" || { echo "cc-remote: cannot install binrun ${pin[1]} at $dir" >&2; exit 1; }
  fi
  rm -rf "$stage"
  printf '%s\n' "$dir/binrun"
}

prove_native() {
  local id="$1" bin="$2" ref="$3" dir="$4"
  pinned_bin "$dir" "$id" "$bin" "$ref" || return 0
  if [ ! -x "$dir/$bin" ]; then
    echo "cc-remote: plugin $id has no executable $bin" >&2
    exit 1
  fi
}

prepare_native() {
  local id="$1" bin="$2" ref="$3" dir="$4" text root runner
  local -a entry
  pinned_bin "$dir" "$id" "$bin" "$ref" || return 0
  text="$(binrun_entry "$dir/$bin.binrun")" || exit
  mapfile -t entry <<< "$text"
  runner="$(prepare_runner "$dir/$bin")" || exit
  root="$(native_root "$HOME" "${entry[1]}")"
  if ! native_hit "$root" "${entry[2]}" "${entry[1]}" "${entry[3]}" "${entry[4]}"; then
    "$runner" -- fetch "$dir/$bin.binrun"
  fi
  verify_native "$root" "${entry[@]}"
}

verify_native() {
  local root="$1" format="$2" digest="$3" path="$4" name="$5" tag="$6" url="$7" stage
  if ! native_hit "$root" "$path" "$digest" "$name" "$tag"; then
    echo "cc-remote: $root is not a daemonkit cache entry for $name $tag $digest" >&2
    exit 1
  fi
  stage="$(mktemp -d "$tmp_dir/native.XXXXXX")"
  fetch "$url" "$stage/asset" sha256 "$digest"
  mkdir "$stage/tree"
  case "$format" in
    "")
      mkdir -p "$(dirname "$stage/tree/$path")"
      cp "$stage/asset" "$stage/tree/$path"
      ;;
    tar.gz) tar -xzf "$stage/asset" -C "$stage/tree" ;;
    zip) unzip -q "$stage/asset" -d "$stage/tree" ;;
  esac
  if [ -e "$stage/tree/meta.json" ] || [ -L "$stage/tree/meta.json" ] || ! native_tree "$stage/tree"; then
    echo "cc-remote: $url is not a plain tree of release members" >&2
    exit 1
  fi
  cp "$root/meta.json" "$stage/tree/meta.json"
  if ! diff -rq "$stage/tree" "$root" >&2; then
    echo "cc-remote: $root differs from $url" >&2
    exit 1
  fi
  rm -rf "$stage"
}

expose_native() {
  local dir="$1" bin="$2" text root runner
  local -a entry
  binrun_launcher "$payload$dir/$bin" "$bin" || return 0
  text="$(binrun_entry "$payload$dir/$bin.binrun")" || exit
  mapfile -t entry <<< "$text"
  root="$(native_root "$HOME" "${entry[1]}")"
  runner="$(runner_dir "$HOME" "$payload$dir/$bin")" || exit
  expose link required "$root"
  expose link required "$runner"
  native_link "$root"
  native_link "$runner"
  if ! native_hit "$payload$root" "${entry[2]}" "${entry[1]}" "${entry[3]}" "${entry[4]}" || ! runner_tree "$payload$runner"; then
    echo "cc-remote: payload $payload lacks a verified ${entry[3]} ${entry[4]} native at $root" >&2
    exit 1
  fi
}

native_link() {
  if [ ! -L "$1" ] || [ "$(readlink "$1")" != "$payload$1" ]; then
    echo "cc-remote: $1 is not a link to the payload copy $payload$1, so the payload cannot own it" >&2
    exit 1
  fi
}

pinned() {
  sort <<'PINS'
{{range .Claude.Plugins}}{{.ID}} {{.Version}}
{{end -}}
PINS
}

healthy_plugins() {
  jq -r --args '.[] | select(.scope == "user" and (.id | IN($ARGS.positional[])) and .enabled and (.errors | length) == 0) | "\(.id) \(.version)"'{{range .Claude.Plugins}} {{q .ID}}{{end}} <<< "$1" \
    | sort
}

check_plugins() {
  local plugins
  plugins="$(claude_json plugin list --json)" || exit
  verify_plugins "$plugins"
}

verify_plugins() {
  local installed
  installed="$(healthy_plugins "$1")"
  if ! diff <(pinned) - <<< "$installed" >&2; then
    echo "plugins: the installed, enabled and loadable plugins differ from the pins" >&2
    exit 1
  fi
}

with_github_token() {
  local askpass="$tmp_dir/askpass"
  if [ -z "$github_token" ]; then
    echo "plugins: a private marketplace needs the GitHub token on stdin" >&2
    exit 1
  fi
  cat > "$askpass" <<'SH'
#!/bin/sh
case "$1" in
  "Username for 'https://github.com': ") echo x-access-token ;;
  "Password for 'https://x-access-token@github.com': ") printf '%s\n' "$GITHUB_TOKEN" ;;
  *) exit 1 ;;
esac
SH
  chmod 700 "$askpass"
  GITHUB_TOKEN="$github_token" GIT_ASKPASS="$askpass" GIT_TERMINAL_PROMPT=0 \
    GIT_CONFIG_NOSYSTEM=1 GIT_CONFIG_GLOBAL=/dev/null \
    GIT_CONFIG_COUNT=1 GIT_CONFIG_KEY_0=http.followRedirects GIT_CONFIG_VALUE_0=false "$@"
}

checkout() {
  local repo="$2" ref="$3" access="$4" dir="$marketplace_dir/$1"
  if [ "$(git -C "$dir" rev-parse HEAD 2> /dev/null)" = "$ref" ]; then
    return
  fi
  rm -rf "$dir"
  git init -q "$dir"
  if [ "$access" = private ]; then
    with_github_token git -C "$dir" fetch -q --depth 1 "https://github.com/$repo.git" "$ref"
  else
    git -C "$dir" fetch -q --depth 1 "https://github.com/$repo.git" "$ref"
  fi
  git -C "$dir" checkout -q FETCH_HEAD
}

localize_plugins() {
  local market="$1" repo="$2" access="$3" dir="$marketplace_dir/$1" manifest localized id name url path ref unpacked
  shift 3
  [ -f "$dir/.claude-plugin/marketplace.json" ] || return 0
  manifest="$(cat "$dir/.claude-plugin/marketplace.json")" || exit
  localized="$manifest"
  for id in "$@"; do
    [ "${id#*@}" = "$market" ] || continue
    name="${id%@*}"
    IFS=$'\t' read -r url path ref < <(jq -r --arg name "$name" '.plugins[] | select(.name == $name and (.source | type) == "object" and .source.source == "git-subdir") | [.source.url, .source.path, .source.ref] | @tsv' <<< "$manifest") || continue
    case "$url" in
      "https://github.com/$repo" | "https://github.com/$repo.git") ;;
      *) continue ;;
    esac
    if [ "$access" = private ]; then
      with_github_token git -C "$dir" fetch -q --depth 1 "https://github.com/$repo.git" "$ref"
    else
      git -C "$dir" fetch -q --depth 1 "https://github.com/$repo.git" "$ref"
    fi
    unpacked="$dir/.cc-remote-plugins/$name"
    rm -rf "$unpacked"
    mkdir -p "$unpacked"
    git -C "$dir" archive "FETCH_HEAD:$path" | tar -x -C "$unpacked"
    manifest="$(jq --arg name "$name" '.plugins |= map(if .name == $name then .source = "./.cc-remote-plugins/\($name)" else . end)' <<< "$manifest")"
  done
  if [ "$manifest" != "$localized" ]; then
    printf '%s\n' "$manifest" > "$dir/.claude-plugin/marketplace.json"
  fi
}

recorded_source() {
{{- if .Closure}}
  marketplace_source "$known" "$1"
{{- else}}
  local known
  known="$(claude_json plugin marketplace list --json)" || exit
  marketplace_source "$known" "$1"
{{- end}}
}

marketplace_source() {
  jq -r --arg name "$2" '.[] | select(.name == $name) | [.source, (.repo // .path), .ref] | map(select(. != null)) | join(" ")' <<< "$1"
}

pin_marketplace() {
  local name="$1" want="$2" source="$3" recorded
  recorded="$(recorded_source "$name")"
  if [ "$recorded" != "$want" ]; then
    if [ -n "$recorded" ]; then
      claude plugin marketplace remove "$name"
    fi
    claude plugin marketplace add "$source"
    added_marketplaces+="$name"$'\n'
  fi
}

verify_marketplace() {
  local recorded
  recorded="$(marketplace_source "$3" "$1")"
  if [ "$recorded" != "$2" ]; then
    echo "cc-remote: marketplace $1 is not registered from $2" >&2
    exit 1
  fi
}

held_declaration() {
  jq -cn --arg repo "$1" --arg branch "$2" '{source: {source: "github", repo: $repo, ref: $branch}, autoUpdate: false}'
}

pin_ref_marketplace() {
  pin_marketplace "$1" "directory $marketplace_dir/$1" "$marketplace_dir/$1"
}

verify_ref_marketplace() {
  verify_marketplace "$1" "directory $marketplace_dir/$1" "$3"
  if [ "$(git -C "$marketplace_dir/$1" rev-parse HEAD)" != "$2" ]; then
    echo "cc-remote: marketplace $1 is not checked out at $2" >&2
    exit 1
  fi
}

pin_branch_marketplace() {
  local name="$1" repo="$2" branch="$3"
  pin_marketplace "$name" "github $repo $branch" "$repo#$branch"
  edit_settings --arg name "$name" --argjson held "$(held_declaration "$repo" "$branch")" ".extraKnownMarketplaces[\$name] = \$held"
}

verify_branch_marketplace() {
  local name="$1" repo="$2" branch="$3"
  verify_marketplace "$name" "github $repo $branch" "$4"
  if ! jq -se --arg name "$name" --argjson held "$(held_declaration "$repo" "$branch")" 'length == 1 and .[0].extraKnownMarketplaces[$name] == $held' "$HOME/.claude/settings.json" > /dev/null; then
    echo "cc-remote: marketplace $name is not declared in Claude settings at branch $branch with auto-update off" >&2
    exit 1
  fi
}

install_plugin() {
  local current
  current="$(jq -r --arg id "$1" '.[] | select(.id == $id and .scope == "user") | .version' <<< "$3")"
  if [ -z "$current" ]; then
    claude plugin install "$1"
  elif [ "$current" != "$2" ]; then
    claude plugin update "$1"
  fi
}

stale_marketplace() {
  local working="$1" pin
  shift
  for pin in "$@"; do
    if ! grep -qxF "$pin" <<< "$working"; then
      return 0
    fi
  done
  return 1
}

install_plugins() {
  local working
  working="$(healthy_plugins "$1")"
{{- range .Claude.Marketplaces}}
{{- $name := .Name}}
{{- with pins .Name}}
  if ! grep -qxF {{q $name}} <<< "$added_marketplaces" && stale_marketplace "$working"{{range .}} {{q .}}{{end}}; then
    claude plugin marketplace update {{q $name}}
  fi
{{- end}}
{{- end}}
{{- range .Claude.Plugins}}
  install_plugin {{q .ID}} {{q .Version}} "$1"
{{- end}}
  check_plugins
}
{{- if and .Cursor .Cursor.Plugins}}

cursor_plugin_dir="$HOME/.cursor/plugins/local"

cursor_plugin_manifest() {
  local dir="$1" version="$2"
  if [ ! -f "$dir/.cursor-plugin/plugin.json" ]; then
    echo "cc-remote: Cursor plugin at $dir lacks .cursor-plugin/plugin.json" >&2
    exit 1
  fi
  if ! jq -se 'length == 1 and (.[0] | type == "object") and (.[0].name | type == "string" and length > 0)' "$dir/.cursor-plugin/plugin.json" > /dev/null; then
    echo "cc-remote: $dir/.cursor-plugin/plugin.json is not one JSON object with a name" >&2
    exit 1
  fi
  if [ -n "$version" ] && ! jq -se --arg version "$version" 'length == 1 and .[0].version == $version' "$dir/.cursor-plugin/plugin.json" > /dev/null; then
    echo "cc-remote: Cursor plugin at $dir is not at version $version" >&2
    exit 1
  fi
}

install_cursor_plugin() {
  local name="$1" repo="$2" ref="$3" subpath="$4" access="$5" version="$6"
  local dir="$cursor_plugin_dir/$name" pin="$repo $ref $subpath" repo_dir stage
  if [ "$(cat "$dir/.cc-remote-pin" 2> /dev/null)" = "$pin" ] && [ -f "$dir/.cursor-plugin/plugin.json" ]; then
    cursor_plugin_manifest "$dir" "$version"
    return
  fi
  repo_dir="$(mktemp -d "$tmp_dir/cursor-repo.XXXXXX")"
  stage="$(mktemp -d "$tmp_dir/cursor-plugin.XXXXXX")"
  git init -q "$repo_dir"
  if [ "$access" = private ]; then
    with_github_token git -C "$repo_dir" fetch -q --depth 1 "https://github.com/$repo.git" "$ref"
  else
    git -C "$repo_dir" fetch -q --depth 1 "https://github.com/$repo.git" "$ref"
  fi
  if [ -n "$subpath" ]; then
    git -C "$repo_dir" archive "FETCH_HEAD:$subpath" | tar -x -C "$stage"
  else
    git -C "$repo_dir" archive FETCH_HEAD | tar -x -C "$stage"
  fi
  cursor_plugin_manifest "$stage" "$version"
  printf '%s\n' "$pin" > "$stage/.cc-remote-pin"
  mkdir -p "$cursor_plugin_dir"
  rm -rf "$dir"
  mv "$stage" "$dir"
  rm -rf "$repo_dir"
}

verify_cursor_plugin() {
  local name="$1" repo="$2" ref="$3" subpath="$4" version="$5"
  local dir="$cursor_plugin_dir/$name" pin="$repo $ref $subpath" bin
  shift 5
  if [ "$(cat "$dir/.cc-remote-pin" 2> /dev/null)" != "$pin" ]; then
    echo "cc-remote: Cursor plugin $name is not installed at $repo $ref" >&2
    exit 1
  fi
  cursor_plugin_manifest "$dir" "$version"
  for bin in "$@"; do
    if [ ! -x "$dir/$bin" ]; then
      echo "cc-remote: Cursor plugin $name has no executable $bin" >&2
      exit 1
    fi
  done
}
{{- end}}

uv_launcher() {
  local bin="$1" python="$2" spec="$3" arg uv
  shift 3
  uv="$(command -v uv)" || return
  printf '#!/bin/sh\nexec %s tool run --python %s' "$(shq "$uv")" "$(shq "$python")"
  for arg in "$@"; do
    printf ' %s' "$(shq "$arg")"
  done
  printf ' --from %s %s "$@"\n' "$(shq "$spec")" "$(shq "$bin")"
}

install_uv_launcher() {
  uv_launcher "$@" > "$tmp_dir/uv-$1"
  chmod 755 "$tmp_dir/uv-$1"
  mv -f "$tmp_dir/uv-$1" "$bin_dir/$1"
}

verify_uv_launcher() {
  if [ ! -x "$bin_dir/$1" ] || ! uv_launcher "$@" | cmp -s "$bin_dir/$1" -; then
    echo "cc-remote: Python tool $1 does not have its pinned first-use launcher" >&2
    exit 1
  fi
}

codex_runtime_root="$HOME/.cache/codex-runtimes/codex-primary-runtime"

install_codex_runtime() {
  local version="$1" url="$2" digest="$3" config="$HOME/.codex/config.toml" download="$tmp_dir/codex-runtime.tar.xz" staging="$tmp_dir/codex-runtime" plugin
  shift 3
  if [ "$(cat "$codex_runtime_root/.cc-remote-digest" 2> /dev/null)" != "$digest" ]; then
    fetch "$url" "$download" sha256 "$digest"
    mkdir "$staging"
    tar -xJf "$download" -C "$staging"
    rm -rf "$codex_runtime_root"
    mkdir -p "$(dirname "$codex_runtime_root")"
    mv "$staging/$(basename "$codex_runtime_root")" "$codex_runtime_root"
    rm -rf "$staging" "$download"
    printf '%s\n' "$digest" > "$codex_runtime_root/.cc-remote-digest"
  fi
  mkdir -p "$HOME/.codex"
  grep -qsF '[marketplaces.openai-primary-runtime]' "$config" \
    || printf '\n[marketplaces.openai-primary-runtime]\nsource_type = "local"\nsource = "%s"\n' "$codex_runtime_root/plugins/openai-primary-runtime" >> "$config"
{{- if .Closure}}
  local codex_plugins
  codex_plugins="$(codex plugin list)" || exit
{{- end}}
  for plugin in "$@"; do
    codex_runtime_plugin "$plugin" "$version" || codex plugin add "$plugin@openai-primary-runtime"
  done
}

codex_runtime_plugin() {
{{- if .Closure}}
  awk -v id="$1@openai-primary-runtime" -v want="installed, enabled $2" \
    '$1 == id && $2 " " $3 " " $4 == want { found = 1 } END { exit !found }' <<< "$codex_plugins"
{{- else}}
  codex plugin list | awk -v id="$1@openai-primary-runtime" -v want="installed, enabled $2" \
    '$1 == id && $2 " " $3 " " $4 == want { found = 1 } END { exit !found }'
{{- end}}
}

verify_codex_runtime() {
  local version="$1" digest="$2" plugin
  shift 2
  verify_pin "$codex_runtime_root" "$digest"
  if [ "$(jq -r .bundleVersion "$codex_runtime_root/runtime.json" 2> /dev/null)" != "$version" ]; then
    echo "cc-remote: the Codex runtime is not at $version" >&2
    exit 1
  fi
{{- if .Closure}}
  local codex_plugins
  codex_plugins="$(codex plugin list)" || exit
{{- end}}
  for plugin in "$@"; do
    if ! codex_runtime_plugin "$plugin" "$version"; then
      echo "cc-remote: Codex runtime plugin $plugin is not installed and enabled at $version" >&2
      exit 1
    fi
  done
}

captain_hook_build() {
  jq -sr 'if length == 1 then .[0].build else error("expected one JSON document") end' "$HOME/.local/share/captain-hook/host/version.json"
}

install_captain_hook() {
  local version="$1" url="$2" digest="$3" download="$tmp_dir/captain-hook.tar.gz"
  if [ "$(captain_hook_build 2> /dev/null)" != "$version" ]; then
    fetch "$url" "$download" sha256 "$digest"
    tar -xzf "$download" -C "$tmp_dir" capt-hookd
    "$tmp_dir/capt-hookd" package-install
  fi
}

verify_captain_hook() {
  local build
  build="$(captain_hook_build)"
  if [ "$build" != "$1" ]; then
    echo "cc-remote: the Captain Hook host is not at $1" >&2
    exit 1
  fi
}

install_codex_hooks() (
  local pin plugins root command hooks="$HOME/.codex/hooks.json" edited
  pin="$(captain_codex_pin)"
  if [ -z "$pin" ]; then
    return
  fi
  plugins="$(claude_json plugin list --json)" || exit
  verify_plugins "$plugins"
  root="$(plugin_path "$plugins" "$(jq -r .ID <<< "$pin")")"
  command="CAPT_HOOK_PROVIDER=codex $(shq "$root/bin/hook")"
  captain_codex_root "$root" "$(jq -r .Version <<< "$pin")"
  umask 077
  mkdir -p "$HOME/.codex"
  if [ ! -f "$hooks" ]; then
    printf '{}\n' > "$hooks"
  fi
  edited="$(mktemp "$hooks.XXXXXX")"
  jq -s --arg command "$command" '
    if length != 1 then error("expected one hooks document") else .[0] end |
    ({{template "captain-codex-definitions"}}) as $captain |
    reduce ($captain | keys_unsorted[]) as $event (.;
      if (.hooks[$event] // [] | index($captain[$event][0])) == null
      then .hooks[$event] += $captain[$event] else . end)
  ' "$hooks" > "$edited"
  if cmp -s "$hooks" "$edited"; then
    rm "$edited"
  else
    mv "$edited" "$hooks"
  fi
)

{{template "captain-codex-helpers" .}}

edit_settings() (
  local settings="$HOME/.claude/settings.json" edited
  umask 077
  mkdir -p "$HOME/.claude"
  if [ ! -f "$settings" ]; then
    echo '{}' > "$settings"
  fi
  edited="$(mktemp "$settings.XXXXXX")"
  jq "$@" "$settings" > "$edited"
  mv "$edited" "$settings"
)

home_go_cache() {
  case "$(go env "$1")" in
    "$HOME"/*) ;;
    *) go env -w "$1=$2" ;;
  esac
}

go_caches() {
  if ! command -v go > /dev/null; then
    return
  fi
  if command -v sprite-env > /dev/null; then
    mkdir -p "$root_cache_dir" 2> /dev/null || sudo -n install -d -m 1777 "$root_cache_dir"
    mkdir -p "$root_cache_dir/go-mod" "$HOME/.cache/go-build" "$HOME/.cache/go-tmp"
    go env -w GOMODCACHE="$root_cache_dir/go-mod" GOCACHE="$HOME/.cache/go-build" GOTMPDIR="$HOME/.cache/go-tmp"
    return
  fi
  home_go_cache GOMODCACHE "$HOME/.cache/go-mod"
  home_go_cache GOCACHE "$HOME/.cache/go-build"
}

mise_data() {
  if command -v sprite-env > /dev/null && [ ! -d "$HOME/.local/share/mise" ]; then
    mkdir -p "$root_cache_dir" 2> /dev/null || sudo -n install -d -m 1777 "$root_cache_dir"
    mkdir -p "$root_cache_dir/mise" "$HOME/.local/share"
    ln -sfnT "$root_cache_dir/mise" "$HOME/.local/share/mise"
  fi
}

claude_env() {
  edit_settings --arg key "$1" --arg value "$2" ".env[\$key] = \$value"
}

synckit_state() {
  local synckit="${XDG_CONFIG_HOME:-$HOME/.config}/synckit"
  if [ ! -f "$synckit/state.json" ]; then
    mkdir -p "$synckit"
    chmod 700 "$synckit"
    (umask 077 && printf '{"host_registry":{"self":"%s@%s","hosts":[]},"schema":{"identity":"synckit-state-v1","version":1,"fingerprint":"%s"},"synckit":{}}\n' "$(id -un)" "$(hostname)" "$1" > "$synckit/state.json")
  fi
  if ! jq -se --arg fingerprint "$1" 'length == 1 and .[0].schema.identity == "synckit-state-v1" and .[0].schema.fingerprint == $fingerprint' "$synckit/state.json" > /dev/null; then
    echo "cc-remote: $synckit/state.json is not synckit-state-v1 at schema fingerprint $1" >&2
    exit 1
  fi
}

service() {
  local name="$1" recipe="exec" word
  shift
  for word in "$@"; do
    recipe="$recipe $(shq "$word")"
  done
  printf '%s\n' "$recipe" > "$state_dir/services/$name.tmp"
  mv "$state_dir/services/$name.tmp" "$state_dir/services/$name"
}

write_supervisor() {
  local name
  mkdir -p "$state_dir/services"
  cat > "$state_dir/supervise.py.tmp" <<'PY'
{{template "supervise.py"}}PY
  chmod 755 "$state_dir/supervise.py.tmp"
  mv "$state_dir/supervise.py.tmp" "$state_dir/supervise.py"
  printf '#!/bin/sh\n' > "$state_dir/start.sh.tmp"
  for name in "$@"; do
    printf 'nohup setsid %s %s > /dev/null 2>&1 < /dev/null &\n' "$(shq "$state_dir/supervise.py")" "$(shq "$name")" >> "$state_dir/start.sh.tmp"
  done
  chmod 755 "$state_dir/start.sh.tmp"
  mv "$state_dir/start.sh.tmp" "$state_dir/start.sh"
}

measure() {
  local sum
  sum="$(sha256sum < "$1")"
  printf '%s bytes sha256 %s' "$(wc -c < "$1")" "${sum%% *}"
}

create_service() {
  local name="$1" out err status http=unknown
  shift
  out="$(mktemp "$tmp_dir/service.XXXXXX")"
  err="$(mktemp "$tmp_dir/service.XXXXXX")"
  if create_sprite_service "cc-remote-$name" --cmd "$state_dir/supervise.py" --args "$name" "$@" --duration 1ms --no-stream > "$out" 2> "$err"; then
    cat "$out"
    cat "$err" >&2
    rm -f "$out" "$err"
  else
    status=$?
    if [ "$status" -eq 22 ] && [ "$(grep -c '^curl: (22) The requested URL returned error: [0-9][0-9][0-9]$' "$err")" -eq 1 ]; then
      http="$(sed -n 's/^curl: (22) The requested URL returned error: \([0-9][0-9][0-9]\)$/\1/p' "$err")"
    fi
    printf 'cc-remote: sprite-env services create cc-remote-%s exited %s; HTTP status %s; response body %s; stderr %s; response and stderr text withheld\n' "$name" "$status" "$http" "$(measure "$out")" "$(measure "$err")" >&2
    rm -f "$out" "$err"
    return "$status"
  fi
}

start_services() {
  local name
  local -a needs=()
  if command -v sprite-env > /dev/null; then
    if sprite-env services get cc-remote-payload > /dev/null 2>&1; then
      needs=(--needs cc-remote-payload)
    fi
    for name in "$@"; do
      queue_artifact create_service "$name" "${needs[@]}"
    done
    drain_artifacts
  else
    "$state_dir/start.sh"
  fi
}

await_services() {
  python3 - "$1" "$state_dir/services" "${@:2}" <<'PY'
import json
import shutil
import socket
import subprocess
import sys
import time

timeout, log_dir, *pairs = sys.argv[1:]
timeout = float(timeout)
supervised = shutil.which("sprite-env") is not None


def running(name, remaining):
    try:
        status = subprocess.run(["sprite-env", "services", "get", "cc-remote-" + name], capture_output=True, text=True, timeout=remaining).stdout
        return json.loads(status)["state"]["status"] == "running"
    except (subprocess.TimeoutExpired, ValueError, KeyError, TypeError):
        return False


def accepts(path, remaining):
    probe = socket.socket(socket.AF_UNIX)
    probe.settimeout(min(1.0, remaining))
    try:
        probe.connect(path)
        return True
    except OSError:
        return False
    finally:
        probe.close()


start = time.monotonic()
for name, path in zip(pairs[::2], pairs[1::2]):
    while True:
        remaining = timeout - (time.monotonic() - start)
        if remaining <= 0:
            print(f"cc-remote: service {name} did not become ready in {time.monotonic() - start:.1f}s (deadline {timeout:g}s): it must be running and {path} must accept a connection; its log is {log_dir}/{name}.log", file=sys.stderr)
            sys.exit(1)
        if (not supervised or running(name, remaining)) and accepts(path, remaining):
            break
        time.sleep(0.1)
PY
}
{{- if .ProcessServices}}

await_running_services() {
  python3 - "$1" "$state_dir/services" "${@:2}" <<'PY'
import json
import os
import shutil
import subprocess
import sys
import time

timeout, log_dir, *names = sys.argv[1:]
timeout = float(timeout)
supervised = shutil.which("sprite-env") is not None


def running(name, remaining):
    try:
        status = subprocess.run(["sprite-env", "services", "get", "cc-remote-" + name], capture_output=True, text=True, timeout=remaining).stdout
        return json.loads(status)["state"]["status"] == "running"
    except (subprocess.TimeoutExpired, ValueError, KeyError, TypeError):
        return False


def locked(name):
    path = os.path.join(log_dir, name + ".lock")
    try:
        st = os.stat(path)
        with open("/proc/locks") as locks:
            for line in locks:
                fields = line.split()
                if len(fields) < 6 or fields[1] != "FLOCK" or fields[3] != "WRITE":
                    continue
                major, minor, inode = fields[5].split(":")
                if (int(major, 16), int(minor, 16), int(inode)) == (os.major(st.st_dev), os.minor(st.st_dev), st.st_ino):
                    return True
    except (OSError, ValueError):
        return False
    return False


start = time.monotonic()
for name in names:
    while True:
        remaining = timeout - (time.monotonic() - start)
        if remaining <= 0:
            print(f"cc-remote: service {name} did not start in {time.monotonic() - start:.1f}s (deadline {timeout:g}s); its log is {log_dir}/{name}.log", file=sys.stderr)
            sys.exit(1)
        if running(name, remaining) if supervised else locked(name):
            break
        time.sleep(0.1)
PY
}
{{- end}}

run_install() {
  local github_token plugins
  local added_marketplaces=
  rm -f "$state_dir/ready"
  if [ "$#" -gt 0 ]; then
    local payload="$1"
{{- range .HomeTrees}}
    expose {{.Kind}} {{.Requirement}} {{home .Path}}
{{- end}}
{{- if .Natives}}
    native_home
{{- end}}
{{- range .Natives}}
    expose_native {{home .Dir}} {{q .Bin}}
{{- end}}
  fi
  IFS= read -r github_token
  mkdir -p "$bin_dir"
  go_caches
  mise_data
{{- range .Tools}}
  queue_artifact {{install . "tool_dir" "bin_dir"}}
{{- end}}
  drain_artifacts
{{- range .Tools}}
{{- range wrappers . "bin_dir"}}
  {{.}}
{{- end}}
{{- end}}
{{- range .UserSystemLinks}}
  ln -sfn {{.Target}} "$bin_dir/"{{q .Bin}}
{{- end}}
{{- range .SystemLinks}}
  ln -sfn "$system_bin_dir/"{{q .}} "$bin_dir/"{{q .}}
{{- end}}
{{- with .CodexRuntime}}
  queue_artifact install_codex_runtime {{q .Version}} {{q .URL}} {{q .SHA256}}{{range .Plugins}} {{q .}}{{end}}
{{- end}}
{{- if and .Closure .Claude.Marketplaces}}
  local known
  known="$(claude_json plugin marketplace list --json)" || exit
{{- end}}
{{- range .Claude.Marketplaces}}
{{- if .Ref}}
  checkout {{q .Name}} {{q .GitHub}} {{q .Ref}} {{if .Private}}private{{else}}public{{end}}
  localize_plugins {{q .Name}} {{q .GitHub}} {{if .Private}}private{{else}}public{{end}}{{range $.Claude.Plugins}} {{q .ID}}{{end}}
  pin_ref_marketplace {{q .Name}}
{{- else}}
  pin_branch_marketplace {{q .Name}} {{q .GitHub}} {{q .Branch}}
{{- end}}
{{- end}}
{{- if .Claude.Plugins}}
  plugins="$(claude_json plugin list --json)" || exit
  if [ "$(healthy_plugins "$plugins")" != "$(pinned)" ]; then
    install_plugins "$plugins"
  fi
{{- end}}
{{- with .Cursor}}
{{- range .Plugins}}
  install_cursor_plugin {{q .Name}} {{q .GitHub}} {{q .Ref}} {{q .Path}} {{if .Private}}private{{else}}public{{end}} {{q .Version}}
{{- end}}
{{- end}}
{{- range .Python.User}}
{{- $tool := .}}
{{- range .Bins}}
  install_uv_launcher {{q .}} {{q $.Python.Version}} {{spec $tool}}{{range $tool.Args}} {{q .}}{{end}}
{{- end}}
{{- end}}
  drain_artifacts
{{- with .CaptainHook}}
  install_captain_hook {{q .Version}} {{q .URL}} {{q .SHA256}}
{{- end}}
{{- if .Prepare}}
  (
    cd "$HOME"
{{- range .Prepare}}
    {{.}}
{{- end}}
  )
{{- end}}
{{- if .CodexRuntime}}
  install_codex_hooks
{{- end}}
  local link_check=spelling
{{- if .Closure}}
  verify_user_links
{{- else}}
  verify_user
{{- end}}
}

run_natives() {
  :
{{- if .Natives}}
  native_home
{{- end}}
{{- range .Natives}}
  prove_native {{q .ID}} {{q .Bin}} {{q .Ref}} {{home .Dir}}
{{- end}}
{{- range .Natives}}
  prepare_native {{q .ID}} {{q .Bin}} {{q .Ref}} {{home .Dir}}
{{- end}}
}

run_publish() {
  local stamp="${1:?publish needs the ready stamp}"
{{- if .Closure}}
  local link_check=resolved
{{- end}}
  verify_system
{{- if .Closure}}
  verify_user
{{- else}}
  verify_user_links
{{- end}}
  mkdir -p "$state_dir"
  printf '%s\n' "$stamp" > "$state_dir/ready"
}

run_ready() {
  local stamp="${1:?ready needs the stamp to compare}"
  if [ "$(cat "$state_dir/ready" 2> /dev/null)" != "$stamp" ]; then
    echo "plugins: this host was not prepared from stamp $stamp" >&2
    exit 1
  fi
}

run_configure() {
  :
{{- range .Configure.Env}}
  require_env {{q .}}
{{- end}}
{{- range $key, $value := .Claude.Env}}
  claude_env {{q $key}} {{expand $value}}
{{- end}}
{{- with .Cookiesync}}
  synckit_state {{q .SchemaFingerprint}}
{{- end}}
{{- range .Configure.Run}}
  {{.}}
{{- end}}
{{- if .Services}}
  local executable
{{- range .Services}}
{{- if .Plugin}}
  local plugins
  plugins="$(claude_json plugin list --json)" || exit
{{- break}}
{{- end}}
{{- end}}
  write_supervisor{{range .Services}} {{q .Name}}{{end}}
{{- range .Services}}
  executable={{executable .}}
  service {{q .Name}}{{if .Env}} env{{range $key, $value := .Env}} {{expand (printf "%s=%s" $key $value)}}{{end}}{{end}} "$executable"{{range slice .Command 1}} {{q .}}{{end}}
{{- end}}
  start_services{{range .Services}} {{q .Name}}{{end}}
{{- if .SocketServices}}
  await_services {{.ReadyTimeout}}{{range .SocketServices}} {{q .Name}} {{home .Ready}}{{end}}
{{- end}}
{{- if .ProcessServices}}
  await_running_services {{.ReadyTimeout}}{{range .ProcessServices}} {{q .Name}}{{end}}
{{- end}}
{{- end}}
{{- if .Cookiesync}}
  cookiesync install
{{- end}}
}
{{- with .Closure}}
progress() {
  mkdir -p "$state_dir"
  printf '%s\n' "$1" > "$state_dir/verify-progress.partial"
  mv -f "$state_dir/verify-progress.partial" "$state_dir/verify-progress"
}

probe() {
  local bin="$1"
  shift
  case "$link_check" in
    full)
      if [ "$#" -gt 0 ]; then
        "$bin" "$@" > /dev/null
      fi
      ;;
    resolved)
      if [ ! -x "$(command -v "$bin")" ]; then
        echo "cc-remote: $bin is not executable" >&2
        exit 1
      fi
      ;;
  esac
}

verify_loader() {
  local missing
  missing="$(python3 "$tmp_dir/loader.py" "$1" | awk '$2 == "=>" && $3 == "not" && $4 == "found" { print $1 }')" || exit
  if [ -n "$missing" ]; then
    echo "cc-remote: $1 cannot load ${missing//$'\n'/ }" >&2
    exit 1
  fi
}

verify_font() {
  local family
  family="$(fc-match -f '%{family}' "$1")" || exit
  if ! tr ',' '\n' <<< "$family" | sed 's/^ *//' | grep -qxF "$1"; then
    echo "cc-remote: fc-match resolves $1 to ${family:-no font}" >&2
    exit 1
  fi
}

verify_closure_bin() {
  if [ -L "$closure_root" ]; then
    verify_link "$system_bin_dir/$1" "$closure_root/usr/bin/$1"
    probe "$system_bin_dir/$1"
    verify_loader "$system_bin_dir/$1"
  elif ! command -v "$1" > /dev/null; then
    echo "cc-remote: $1 is not on PATH" >&2
    exit 1
  fi
}
{{- end}}

verify_system() {
  :
{{- range .System}}
{{- if $.Closure}}
  progress {{q (print "system:" .Name)}}
{{- range probedSystem . "system_tool_dir" "system_bin_dir" $.ManagedSystemBins}}
  {{.}}
{{- end}}
{{- else}}
{{- range verifySystem . "system_tool_dir" "system_bin_dir" $.ManagedSystemBins}}
  {{.}}
{{- end}}
{{- end}}
{{- end}}
{{- range .Python.System}}
{{- $tool := .}}
{{- range .Bins}}
{{- if $.Closure}}
  progress {{q (print "python_system:" .)}}
  verify_bin {{q .}}
  probe {{q .}}{{range $tool.Verify}} {{q .}}{{end}}
{{- else}}
  verify_bin {{q .}}{{range $tool.Verify}} {{q .}}{{end}}
{{- end}}
{{- end}}
{{- end}}
{{- with .Closure}}
  cat > "$tmp_dir/loader.py" <<'PY'
{{template "loader.py"}}PY
{{- range .Bins}}
  progress {{q (print "closure_bin:" .)}}
  verify_closure_bin {{q .}}
{{- end}}
{{- range $i, $consumer := .Consumers}}
  progress {{q (print "consumer:" $i)}}
  verify_loader {{consumer $consumer}}
{{- end}}
{{- range $i, $font := .Fonts}}
  progress {{q (print "font:" $i)}}
  verify_font {{q $font}}
{{- end}}
{{- end}}
}

verify_user_links() {
  :
{{- range .Tools}}
{{- if $.Closure}}
  progress {{q (print "tool:" .Name)}}
{{- range probed . "tool_dir" "bin_dir"}}
  {{.}}
{{- end}}
{{- else}}
{{- range verify . "tool_dir" "bin_dir"}}
  {{.}}
{{- end}}
{{- end}}
{{- end}}
{{- range .UserSystemLinks}}
{{- if $.Closure}}
  progress {{q (print "link:" .Bin)}}
  verify_link "$bin_dir/"{{q .Bin}} {{.Target}}
  probe "$bin_dir/"{{q .Bin}}{{range .Verify}} {{q .}}{{end}}
{{- else}}
  verify_link "$bin_dir/"{{q .Bin}} {{.Target}}{{range .Verify}} {{q .}}{{end}}
{{- end}}
{{- end}}
{{- range .SystemLinks}}
{{- if $.Closure}}
  progress {{q (print "link:" .)}}
{{- end}}
  verify_link "$bin_dir/"{{q .}} "$system_bin_dir/"{{q .}}
{{- if $.Closure}}
  probe "$bin_dir/"{{q .}}
{{- end}}
{{- end}}
}

verify_user() {
  verify_user_links
{{- if .Claude.Marketplaces}}
  local known
{{- if $.Closure}}
  progress marketplaces
{{- end}}
  known="$(claude_json plugin marketplace list --json)" || exit
{{- end}}
{{- range .Claude.Marketplaces}}
{{- if $.Closure}}
  progress {{q (print "marketplace:" .Name)}}
{{- end}}
{{- if .Ref}}
  verify_ref_marketplace {{q .Name}} {{q .Ref}} "$known"
{{- else}}
  verify_branch_marketplace {{q .Name}} {{q .GitHub}} {{q .Branch}} "$known"
{{- end}}
{{- end}}
{{- if .Claude.Plugins}}
  local plugins
{{- if $.Closure}}
  progress plugins
{{- end}}
  plugins="$(claude_json plugin list --json)" || exit
  verify_plugins "$plugins"
{{- range .Claude.Plugins}}
{{- $plugin := .}}
{{- if and $.Closure .Bins}}
  progress {{q (print "plugin:" .ID)}}
{{- end}}
{{- range .Bins}}
  verify_plugin_bin {{q $plugin.ID}} {{q .}} {{q (pluginRef $plugin)}} "$plugins"
{{- end}}
{{- end}}
{{- end}}
{{- with .Cursor}}
{{- range .Plugins}}
{{- if $.Closure}}
  progress {{q (print "cursor_plugin:" .Name)}}
{{- end}}
  verify_cursor_plugin {{q .Name}} {{q .GitHub}} {{q .Ref}} {{q .Path}} {{q .Version}}{{range .Bins}} {{q .}}{{end}}
{{- end}}
{{- end}}
{{- range .Python.User}}
{{- $tool := .}}
{{- range .Bins}}
{{- if $.Closure}}
  progress {{q (print "python_user:" .)}}
{{- end}}
  verify_uv_launcher {{q .}} {{q $.Python.Version}} {{spec $tool}}{{range $tool.Args}} {{q .}}{{end}}
{{- end}}
{{- end}}
{{- with .CodexRuntime}}
{{- if $.Closure}}
  progress codex_runtime
{{- end}}
  verify_codex_runtime {{q .Version}} {{q .SHA256}}{{range .Plugins}} {{q .}}{{end}}
{{- end}}
{{- with .CaptainHook}}
{{- if $.Closure}}
  progress captain_hook
{{- end}}
  verify_captain_hook {{q .Version}}
{{- end}}
}

case "$phase" in
  install) run_install "${@:2}" ;;
  natives) run_natives ;;
  publish) run_publish "${2:-}" ;;
  ready) run_ready "${2:-}" ;;
  configure) run_configure ;;
  verify)
    verify_system
    verify_user
    ;;
  *)
    echo "usage: plugins.sh install [PAYLOAD_DIR]|natives|publish STAMP|ready STAMP|configure|verify" >&2
    exit 2
    ;;
esac

{{define "captain-codex-helpers" -}}
captain_codex_pin() {
  jq -cr '[.[]? | select(.ID | startswith("captain-hook@"))] | if length > 1 then error("multiple Captain Hook plugins in inventory") else .[] end' <<'JSON'
{{json .Claude.Plugins}}
JSON
}

captain_codex_root() {
  if [ ! -x "$1/bin/hook" ] || ! jq -se --arg version "$2" 'length == 1 and .[0].name == "captain-hook" and .[0].version == $version' "$1/.claude-plugin/plugin.json" > /dev/null; then
    echo "cc-remote: Captain Hook plugin at $1 is not executable at $2" >&2
    exit 1
  fi
}
{{- end}}

{{define "captain-codex-definitions" -}}
reduce ["SessionStart", "UserPromptSubmit", "PreToolUse", "PostToolUse", "Stop"][] as $event
  ({}; .[$event] = [{hooks: [{type: "command", command: ($command + " run " + $event)}]}])
{{- end}}
