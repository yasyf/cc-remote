package boat

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/yasyf/cc-remote/internal/providers"
)

const (
	defaultSSHUser = "user"
	sshPort        = 22
)

type keys struct{ dir string }

func (p *Provider) keys() keys { return keys{dir: filepath.Join(p.StateDir, Name, "ssh")} }

func (k keys) identity(id string) string   { return filepath.Join(k.dir, id) }
func (k keys) knownHosts(id string) string { return filepath.Join(k.dir, id+".known_hosts") }
func (k keys) lock(id string) string       { return filepath.Join(k.dir, id+".lock") }

func (k keys) remove(id string) error {
	for _, path := range []string{k.identity(id), k.identity(id) + ".pub", k.knownHosts(id), k.lock(id)} {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

func Alias(id string) string { return id + ".boat.cc-remote" }

type sshKeyRequest struct {
	Key string `json:"key"`
}

type sshKeyResponse struct {
	MachineIP   string `json:"machineIp"`
	SSHUser     string `json:"sshUser"`
	SSHEndpoint string `json:"sshEndpoint"`
	HostKey     string `json:"hostKey"`
}

func (p *Provider) Access(ctx context.Context, id string) (providers.Access, error) {
	target, err := p.target(ctx, id)
	if err != nil {
		return providers.Access{}, err
	}
	return providers.Access{Kind: providers.AccessOpenSSH, SSH: target}, nil
}

func (p *Provider) target(ctx context.Context, id string) (providers.Target, error) {
	keys := p.keys()
	_, statErr := os.Stat(keys.identity(id))
	existed := statErr == nil
	if err := p.ensureKey(ctx, keys, id); err != nil {
		return providers.Target{}, err
	}
	public, err := os.ReadFile(keys.identity(id) + ".pub")
	if err != nil {
		return providers.Target{}, err
	}
	var out sshKeyResponse
	if err := p.doJSON(ctx, http.MethodPost, "/sandboxes/"+url.PathEscape(id)+"/sshkey", nil, sshKeyRequest{Key: strings.TrimSpace(string(public))}, &out); err != nil {
		mapped := mapSandboxNotFound(id, "sshkey", err)
		if !existed && errors.Is(mapped, providers.ErrNotFound) {
			_ = keys.remove(id)
		}
		return providers.Target{}, mapped
	}
	fields := strings.Fields(out.HostKey)
	if len(fields) < 2 {
		return providers.Target{}, fmt.Errorf("boat sandbox %s returned no ssh host key", id)
	}
	if err := providers.WriteFileAtomic(keys.knownHosts(id), []byte(Alias(id)+" "+fields[0]+" "+fields[1]+"\n"), 0o600); err != nil {
		return providers.Target{}, err
	}
	host, port, err := parseSSHEndpoint(out.SSHEndpoint, out.MachineIP)
	if err != nil {
		return providers.Target{}, fmt.Errorf("boat sandbox %s ssh endpoint: %w", id, err)
	}
	return providers.Target{
		Host:         host,
		Port:         port,
		User:         cmp.Or(out.SSHUser, defaultSSHUser),
		IdentityFile: keys.identity(id),
		HostKeyPolicy: providers.HostKeyPolicy{
			Mode:           providers.HostKeyPinned,
			Alias:          Alias(id),
			KnownHostsFile: keys.knownHosts(id),
		},
	}, nil
}

func parseSSHEndpoint(endpoint, machineIP string) (string, int, error) {
	if endpoint != "" {
		host, rawPort, err := net.SplitHostPort(endpoint)
		if err != nil {
			return "", 0, err
		}
		port, err := strconv.Atoi(rawPort)
		if err != nil || port <= 0 {
			return "", 0, fmt.Errorf("invalid port %q", rawPort)
		}
		return host, port, nil
	}
	if machineIP != "" {
		return machineIP, sshPort, nil
	}
	return "", 0, errors.New("returned neither sshEndpoint nor machineIp")
}

func (p *Provider) ensureKey(ctx context.Context, keys keys, id string) (err error) {
	if err := os.MkdirAll(keys.dir, 0o700); err != nil {
		return err
	}
	lock, err := os.OpenFile(keys.lock(id), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, lock.Close()) }()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	if _, err := os.Stat(keys.identity(id)); !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	_, err = providers.Output(ctx, p.Runner, providers.Command{
		Name: "ssh-keygen",
		Args: []string{"-q", "-t", "ed25519", "-N", "", "-C", "cc-remote " + id, "-f", keys.identity(id)},
	})
	return err
}
