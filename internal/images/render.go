package images

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"text/template"
	"time"

	assets "github.com/yasyf/cc-remote/images"
	"github.com/yasyf/cc-remote/internal/remote"
)

const (
	StartPath   = "/usr/local/bin/cc-remote-start"
	PluginsPath = "$HOME/.cc-remote/plugins.sh"

	toolDomain   = "cc-remote/tools/v1"
	imageDomain  = "cc-remote/image/v1"
	inputsDomain = "cc-remote/image-inputs/v1"
	stampDomain  = "cc-remote/ready/v1"

	DefaultPlatform = "linux/amd64"
)

type Scripts struct {
	ProvisionScript []byte
	Plugins         []byte
	Env             []string
}

type Context struct {
	Image      Image
	Profile    string
	Platform   string
	Private    bool
	Dockerfile []byte
	Provision  []byte
	Start      []byte
	Plugins    []byte
	Finalize   []byte
	Manifest   []byte
}

type dockerfileView struct {
	Image
	Home     string
	Private  bool
	Manifest string
	Layers   []string
}

type exposure string

const (
	exposeLink     exposure = "link"
	exposeChildren exposure = "children"
	exposeCopy     exposure = "copy"
)

type requirement string

const (
	required requirement = "required"
	optional requirement = "optional"
)

type tree struct {
	Kind        exposure
	Requirement requirement
	Path        string
}

var (
	readyTimeout  = 30 * time.Second
	closureShares = []string{"mime", "glib-2.0/schemas", "icons"}
	Platforms     = []string{"linux/amd64", "linux/arm64"}
	templates     = []string{"artifacts.sh", "provision.sh", "plugins.sh", "supervise.py", "capture.py", "loader.py", "namespace/Dockerfile"}
)

type closureLink struct {
	Path        string      `json:"path"`
	Target      string      `json:"target"`
	Requirement requirement `json:"requirement"`
}

type closureView struct {
	AptPayload
	Links []closureLink `json:"links"`
}

type native struct {
	ID  string
	Ref string
	Dir string
	Bin string
}

type systemLink struct {
	Bin    string
	Target string
	Verify []string
}

type view struct {
	Inventory
	Tools             []Artifact
	Prepare           []string
	Cursor            *Cursor
	Services          []Service
	SocketServices    []Service
	ProcessServices   []Service
	SystemTrees       []tree
	HomeTrees         []tree
	ReadyTimeout      float64
	Natives           []native
	Closure           *closureView
	ManagedSystemBins []string
	CodexHooks        bool
	SystemLinks       []string
	UserSystemLinks   []systemLink
}

func newView(inv Inventory, profile string, managedSystemBins ...string) view {
	tools := inv.effectiveTools(profile)
	cur := inv.effectiveCursor(profile)
	services := inv.effectiveServices(profile)
	var socketServices, processServices []Service
	for _, s := range services {
		if s.Ready != "" {
			socketServices = append(socketServices, s)
		} else {
			processServices = append(processServices, s)
		}
	}
	return view{
		Inventory:         inv,
		Tools:             tools,
		Prepare:           slices.Concat(inv.Prepare, inv.Profiles[profile].Prepare),
		Cursor:            cur,
		Services:          services,
		SocketServices:    socketServices,
		ProcessServices:   processServices,
		SystemTrees:       systemTrees(inv),
		HomeTrees:         homeTrees(inv, tools, cur),
		ReadyTimeout:      readyTimeout.Seconds(),
		Natives:           natives(inv),
		Closure:           closure(inv),
		ManagedSystemBins: slices.Clone(managedSystemBins),
		CodexHooks:        codexHooks(inv, tools),
		SystemLinks:       systemLinks(inv, managedSystemBins),
		UserSystemLinks:   userSystemLinks(inv, managedSystemBins),
	}
}

func systemLinks(inv Inventory, managedSystemBins []string) []string {
	if len(managedSystemBins) == 0 {
		return inv.Links
	}
	var links []string
	for _, link := range inv.Links {
		if !slices.Contains(managedSystemBins, link) {
			links = append(links, link)
		}
	}
	return links
}

func userSystemLinks(inv Inventory, managedSystemBins []string) []systemLink {
	if len(managedSystemBins) == 0 {
		return nil
	}
	var links []systemLink
	for _, a := range inv.System {
		bins := a.bins()
		for _, bin := range slices.Sorted(maps.Keys(bins)) {
			if !slices.Contains(managedSystemBins, bin) {
				continue
			}
			target := quote(bins[bin])
			if a.Format != Deb {
				target = under("system_tool_dir", a.dir()+"/"+bins[bin])
			}
			links = append(links, systemLink{Bin: bin, Target: target, Verify: a.Verify})
		}
	}
	return links
}

func newSystemView(inv Inventory) view {
	return view{Inventory: inv, SystemTrees: systemTrees(inv)}
}

func systemTrees(inv Inventory) []tree {
	var trees []tree
	for _, a := range inv.System {
		if a.Format != Deb {
			trees = append(trees, tree{exposeLink, required, "/opt/cc-remote/tools/" + a.dir()})
		}
	}
	for _, tool := range inv.Python.System {
		trees = append(trees, tree{exposeLink, required, "/opt/uv/tools/" + uvToolDir(tool)})
		for _, bin := range tool.Bins {
			trees = append(trees, tree{exposeCopy, required, "/usr/local/bin/" + bin})
		}
	}
	if len(inv.Python.System) > 0 {
		trees = append(trees, tree{exposeLink, required, "/opt/uv/python"})
	}
	if c := closure(inv); c != nil {
		trees = append(trees, tree{exposeLink, required, ClosurePath})
		for _, link := range c.Links {
			trees = append(trees, tree{exposeCopy, link.Requirement, link.Path})
		}
	}
	return trees
}

func closure(inv Inventory) *closureView {
	payload := inv.Apt.Payload
	if payload == nil {
		return nil
	}
	c := &closureView{AptPayload: *payload}
	for _, bin := range payload.Bins {
		c.Links = append(c.Links, closureLink{"/usr/local/bin/" + bin, "usr/bin/" + bin, required})
	}
	for _, share := range closureShares {
		c.Links = append(c.Links, closureLink{"/usr/local/share/" + share, "usr/share/" + share, optional})
	}
	return c
}

func homeTrees(inv Inventory, tools []Artifact, cur *Cursor) []tree {
	var trees []tree
	for _, a := range tools {
		rel := ".local/share/cc-remote/tools/" + a.dir()
		if a.Dest != "" {
			rel = a.Dest
		}
		trees = append(trees, tree{exposeLink, required, rel})
	}
	settings := len(inv.Claude.Plugins) > 0
	for _, marketplace := range inv.Claude.Marketplaces {
		if marketplace.Ref != "" {
			trees = append(trees, tree{exposeLink, required, ".local/share/cc-remote/marketplaces/" + marketplace.Name})
		} else {
			trees = append(trees, tree{exposeCopy, required, ".claude/plugins/marketplaces/" + marketplace.Name})
			settings = true
		}
	}
	for _, plugin := range inv.Claude.Plugins {
		trees = append(trees, tree{exposeCopy, required, pluginCacheDir(plugin)})
	}
	if len(inv.Claude.Plugins) > 0 {
		trees = append(trees, tree{exposeCopy, required, ".claude/plugins/installed_plugins.json"})
	}
	if len(inv.Claude.Marketplaces) > 0 {
		trees = append(trees, tree{exposeCopy, required, ".claude/plugins/known_marketplaces.json"})
	}
	if settings {
		trees = append(trees, tree{exposeCopy, required, ".claude/settings.json"})
	}
	if cur != nil {
		for _, plugin := range cur.Plugins {
			trees = append(trees, tree{exposeCopy, required, ".cursor/plugins/local/" + plugin.Name})
		}
	}
	if inv.CodexRuntime != nil {
		trees = append(trees,
			tree{exposeLink, required, ".cache/codex-runtimes/codex-primary-runtime"},
			tree{exposeCopy, required, ".codex/config.toml"},
			tree{exposeCopy, required, ".codex/plugins/cache/openai-primary-runtime"},
		)
	}
	if codexHooks(inv, tools) {
		trees = append(trees, tree{exposeCopy, optional, ".codex/hooks.json"})
	}
	if inv.CaptainHook != nil {
		trees = append(trees, tree{exposeChildren, required, ".daemonkit/tools/capt-hook/" + inv.CaptainHook.Version})
	}
	if inv.CaptainHook != nil || len(inv.Python.User) > 0 {
		trees = append(trees, tree{exposeLink, optional, ".local/share/uv/python"})
	}
	return trees
}

func codexHooks(inv Inventory, tools []Artifact) bool {
	return inv.CodexRuntime != nil || inv.provides("codex") || providesIn(tools, "codex")
}

func homeLayers(inv Inventory, tools []Artifact) []string {
	var layers []string
	if inv.CodexRuntime != nil {
		layers = append(layers, ".cache/codex-runtimes")
	}
	if slices.ContainsFunc(tools, func(a Artifact) bool { return a.Dest == "" }) {
		layers = append(layers, ".local/share/cc-remote/tools")
	}
	return layers
}

func pluginCacheDir(plugin Plugin) string {
	name, marketplace, _ := strings.Cut(plugin.ID, "@")
	return ".claude/plugins/cache/" + marketplace + "/" + name + "/" + plugin.Version
}

func natives(inv Inventory) []native {
	refs := map[string]string{}
	for _, marketplace := range inv.Claude.Marketplaces {
		refs[marketplace.Name] = marketplace.Ref
	}
	var candidates []native
	for _, plugin := range inv.Claude.Plugins {
		name, marketplace, _ := strings.Cut(plugin.ID, "@")
		if name == "captain-hook" || refs[marketplace] == "" {
			continue
		}
		bins := slices.Clone(plugin.Bins)
		for _, service := range inv.Services {
			if service.Plugin == plugin.ID {
				bins = append(bins, service.Command[0])
			}
		}
		for _, bin := range bins {
			candidate := native{plugin.ID, refs[marketplace], pluginCacheDir(plugin), bin}
			if !slices.Contains(candidates, candidate) {
				candidates = append(candidates, candidate)
			}
		}
	}
	return candidates
}

func uvToolDir(tool PythonTool) string {
	name, _, _ := strings.Cut(cmp.Or(tool.Package, tool.Name), "[")
	return name
}

func Render(inv Inventory, profile string, managedSystemBins ...string) (Scripts, error) {
	bound, err := parse(inv)
	if err != nil {
		return Scripts{}, err
	}
	return renderScripts(bound, inv, profile, managedSystemBins)
}

func renderScripts(bound *template.Template, inv Inventory, profile string, managedSystemBins []string) (Scripts, error) {
	data := newView(inv, profile, managedSystemBins...)
	provision, err := execute(bound, "provision.sh", data)
	if err != nil {
		return Scripts{}, err
	}
	plugins, err := execute(bound, "plugins.sh", data)
	if err != nil {
		return Scripts{}, err
	}
	return Scripts{ProvisionScript: provision, Plugins: plugins, Env: slices.Clone(inv.Configure.Env)}, nil
}

func RenderImage(inv Inventory, profile, platform string) (Context, error) {
	return renderImage(assets.FS, inv, profile, platform)
}

func renderImage(fsys fs.FS, inv Inventory, profile, platform string) (Context, error) {
	if inv.Image == nil {
		return Context{}, errors.New("inventory has no image section")
	}
	if !slices.Contains(Platforms, platform) {
		return Context{}, fmt.Errorf("image platform %q: an image targets one of %s", platform, strings.Join(Platforms, ", "))
	}
	inv.Apt.Payload = nil
	bound, err := parseFrom(fsys, inv, templates...)
	if err != nil {
		return Context{}, err
	}
	scripts, err := renderScripts(bound, inv, profile, nil)
	if err != nil {
		return Context{}, err
	}
	home := "/home/" + inv.Image.User
	private := inv.PrivateSources(profile)
	dockerfile, err := execute(bound, "Dockerfile", dockerfileView{Image: *inv.Image, Home: home, Private: private, Manifest: ManifestPath, Layers: homeLayers(inv, inv.effectiveTools(profile))})
	if err != nil {
		return Context{}, err
	}
	provision, err := execute(bound, "provision.sh", newSystemView(inv))
	if err != nil {
		return Context{}, err
	}
	start, err := fs.ReadFile(fsys, "start.sh")
	if err != nil {
		return Context{}, err
	}
	finalize, err := fs.ReadFile(fsys, "namespace/finalize.sh")
	if err != nil {
		return Context{}, err
	}
	image := Context{
		Image:      *inv.Image,
		Profile:    profile,
		Platform:   platform,
		Private:    private,
		Dockerfile: dockerfile,
		Provision:  provision,
		Start:      start,
		Plugins:    scripts.Plugins,
		Finalize:   finalize,
	}
	if image.Manifest, err = bakedOf(inv, profile, platform, image.Inputs(), scripts, home); err != nil {
		return Context{}, err
	}
	return image, nil
}

func (s Scripts) Fingerprint() string {
	return fingerprint(toolDomain, file{"provision.sh", s.ProvisionScript}, file{"plugins.sh", s.Plugins})
}

func Stamp(scripts Scripts, image *Context, payload, packages string) string {
	files := []file{{"tools", []byte(scripts.Fingerprint())}}
	if image != nil {
		files = append(files, file{"image", []byte(image.Fingerprint())})
	}
	if payload != "" {
		files = append(files, file{"payload", []byte(payload)})
	}
	if packages != "" {
		files = append(files, file{"packages", []byte(packages)})
	}
	return fingerprint(stampDomain, files...)
}

func (c Context) Fingerprint() string {
	return fingerprint(imageDomain, c.files()...)
}

func (c Context) Write(dir string) error {
	for _, f := range c.files() {
		if err := os.WriteFile(filepath.Join(dir, f.name), f.data, 0o600); err != nil {
			return fmt.Errorf("write image context: %w", err)
		}
	}
	return nil
}

func (c Context) Inputs() string {
	return fingerprint(inputsDomain, append(c.inputs(), file{"platform", []byte(c.Platform)})...)
}

func (c Context) inputs() []file {
	return []file{{"Dockerfile", c.Dockerfile}, {"provision.sh", c.Provision}, {"start.sh", c.Start}, {"plugins.sh", c.Plugins}, {"finalize.sh", c.Finalize}}
}

func (c Context) files() []file {
	return append(c.inputs(), file{"baked.json", c.Manifest})
}

type file struct {
	name string
	data []byte
}

func fingerprint(domain string, files ...file) string {
	hash := sha256.New()
	hash.Write(fmt.Appendf(nil, "%s\n", domain))
	for _, f := range files {
		hash.Write(fmt.Appendf(nil, "%s %d\n", f.name, len(f.data)))
		hash.Write(f.data)
	}
	return hex.EncodeToString(hash.Sum(nil))
}

func parse(inv Inventory) (*template.Template, error) {
	return parseFrom(assets.FS, inv, templates...)
}

func parseFrom(fsys fs.FS, inv Inventory, files ...string) (*template.Template, error) {
	refs := map[string]string{}
	for _, marketplace := range inv.Claude.Marketplaces {
		refs[marketplace.Name] = marketplace.Ref
	}
	spec := func(tool PythonTool) string {
		pkg := cmp.Or(tool.Package, tool.Name)
		if tool.Version != "" {
			return quote(pkg + "==" + tool.Version)
		}
		return quote(pkg+" @ git+file://") + `"$marketplace_dir"` + quote("/"+tool.Marketplace+"@"+refs[tool.Marketplace])
	}
	t, err := template.New("").Funcs(template.FuncMap{
		"q":             quote,
		"json":          indentJSON,
		"install":       installCall,
		"installSystem": installSystemCall,
		"stage":         stageCall,
		"createSpriteService": func() string {
			return remote.CreateServiceFunc("sprite-env")
		},
		"debs": func(artifacts []Artifact) bool {
			return slices.ContainsFunc(artifacts, func(a Artifact) bool { return a.Format == Deb })
		},
		"verify":       verifyCalls,
		"verifySystem": verifySystemCalls,
		"wrappers":     wrapperCalls,
		"wrapped":      wrapped,
		"probed":       probedCalls,
		"probedSystem": probedSystemCalls,
		"expand":       expand,
		"executable":   serviceExecutable,
		"spec":         spec,
		"under":        under,
		"home": func(rel string) string {
			return under("HOME", rel)
		},
		"consumer": func(p string) string {
			if strings.HasPrefix(p, "/") {
				return quote(p)
			}
			return under("HOME", p)
		},
		"pins": func(marketplace string) []string {
			var pins []string
			for _, plugin := range inv.Claude.Plugins {
				if _, owner, _ := strings.Cut(plugin.ID, "@"); owner == marketplace {
					pins = append(pins, plugin.ID+" "+plugin.Version)
				}
			}
			return pins
		},
		"pluginRef": func(plugin Plugin) string {
			_, marketplace, _ := strings.Cut(plugin.ID, "@")
			return refs[marketplace]
		},
	}).ParseFS(fsys, files...)
	if err != nil {
		return nil, fmt.Errorf("parse image templates: %w", err)
	}
	return t, nil
}

func execute(t *template.Template, name string, data any) ([]byte, error) {
	var out bytes.Buffer
	if err := t.ExecuteTemplate(&out, name, data); err != nil {
		return nil, fmt.Errorf("render %s: %w", name, err)
	}
	return out.Bytes(), nil
}

func quote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func expand(s string) string {
	var out strings.Builder
	out.WriteByte('"')
	last := 0
	for _, match := range reference.FindAllStringSubmatchIndex(s, -1) {
		out.WriteString(escapeDoubleQuoted(s[last:match[0]]))
		out.WriteString("${" + s[match[2]:match[3]] + "}")
		last = match[1]
	}
	out.WriteString(escapeDoubleQuoted(s[last:]))
	out.WriteByte('"')
	return out.String()
}

func escapeDoubleQuoted(s string) string {
	return strings.NewReplacer(`\`, `\\`, `"`, `\"`, "$", `\$`, "`", "\\`").Replace(s)
}

func indentJSON(v any) (string, error) {
	out, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return "", fmt.Errorf("render managed settings: %w", err)
	}
	return string(out), nil
}

func under(dirVar, rel string) string {
	return `"$` + dirVar + `/"` + quote(rel)
}

func artifactDir(a Artifact, toolDir string) string {
	if a.Dest != "" {
		return under("HOME", a.Dest)
	}
	return under(toolDir, a.dir())
}

func installCall(a Artifact, toolDir, binDir string) string {
	return installSystemCall(a, toolDir, binDir, nil)
}

func installSystemCall(a Artifact, toolDir, binDir string, skip []string) string {
	algorithm, digest := a.digest()
	bins := a.bins()
	words := make([]string, 0, 9+2*len(bins))
	words = append(words,
		"install_artifact", quote(a.Name), quote(a.Version), quote(a.URL), algorithm, quote(digest), string(a.Format),
		artifactDir(a, toolDir), `"$`+binDir+`"`,
	)
	for _, bin := range slices.Sorted(maps.Keys(bins)) {
		if slices.Contains(skip, bin) {
			continue
		}
		words = append(words, quote(a.link(bin)), quote(bins[bin]))
	}
	return strings.Join(words, " ")
}

func stageCall(a Artifact) string {
	algorithm, digest := a.digest()
	return strings.Join([]string{"stage_deb", quote(a.Name), quote(a.Version), quote(a.URL), algorithm, quote(digest)}, " ")
}

func verifyCalls(a Artifact, toolDir, binDir string) []string {
	return verifySystemCalls(a, toolDir, binDir, nil)
}

func verifySystemCalls(a Artifact, toolDir, binDir string, skip []string) []string {
	return linkCalls(a, toolDir, binDir, skip, func(link, target string, args []string) []string {
		return []string{strings.Join(append([]string{"verify_link", link, target}, args...), " ")}
	})
}

func probedCalls(a Artifact, toolDir, binDir string) []string {
	return probedSystemCalls(a, toolDir, binDir, nil)
}

func probedSystemCalls(a Artifact, toolDir, binDir string, skip []string) []string {
	return linkCalls(a, toolDir, binDir, skip, func(link, target string, args []string) []string {
		return []string{
			"verify_link " + link + " " + target,
			strings.Join(append([]string{"probe", link}, args...), " "),
		}
	})
}

func linkCalls(a Artifact, toolDir, binDir string, skip []string, check func(link, target string, args []string) []string) []string {
	_, digest := a.digest()
	bins := a.bins()
	args := make([]string, 0, len(a.Verify))
	for _, arg := range a.Verify {
		args = append(args, quote(arg))
	}
	calls := make([]string, 0, 1+2*len(bins))
	calls = append(calls, "verify_pin "+artifactDir(a, toolDir)+" "+quote(digest))
	for _, bin := range slices.Sorted(maps.Keys(bins)) {
		if slices.Contains(skip, bin) {
			continue
		}
		target := quote(bins[bin])
		if a.Format != Deb {
			if a.Dest != "" {
				target = under("HOME", a.Dest+"/"+bins[bin])
			} else {
				target = under(toolDir, a.dir()+"/"+bins[bin])
			}
		}
		calls = append(calls, check(under(binDir, a.link(bin)), target, args)...)
		if _, ok := a.Wrap[bin]; ok {
			calls = append(calls, "verify_wrapper "+under(binDir, bin))
		}
	}
	return calls
}

func wrapperCalls(a Artifact, binDir string) []string {
	calls := make([]string, 0, len(a.Wrap))
	for _, bin := range slices.Sorted(maps.Keys(a.Wrap)) {
		calls = append(calls, "install_wrapper "+under(binDir, bin)+" "+quote(a.wrappers[bin]))
	}
	return calls
}

func wrapped(tools []Artifact) bool {
	return slices.ContainsFunc(tools, func(a Artifact) bool { return len(a.Wrap) > 0 })
}

func serviceExecutable(s Service) string {
	if s.Plugin != "" {
		return `"$(plugin_path "$plugins" ` + quote(s.Plugin) + `)/"` + quote(s.Command[0])
	}
	return `"$(command -v ` + quote(s.Command[0]) + `)"`
}
