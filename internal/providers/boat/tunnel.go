package boat

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/yasyf/cc-remote/internal/providers"
)

const (
	handshakeWithin = 2 * time.Minute
	keepAliveEvery  = 15 * time.Second
	keepAliveMisses = 3
)

func (p *Provider) Tunnel(ctx context.Context, id string) (providers.Tunnel, error) {
	target, err := p.target(ctx, id)
	if err != nil {
		return nil, err
	}
	private, err := os.ReadFile(target.IdentityFile)
	if err != nil {
		return nil, err
	}
	signer, err := ssh.ParsePrivateKey(private)
	if err != nil {
		return nil, fmt.Errorf("reading the ssh key of boat sandbox %s: %w", id, err)
	}
	known, err := os.ReadFile(target.HostKeyPolicy.KnownHostsFile)
	if err != nil {
		return nil, err
	}
	_, _, pinned, _, _, err := ssh.ParseKnownHosts(known)
	if err != nil {
		return nil, fmt.Errorf("reading the pinned host key of boat sandbox %s: %w", id, err)
	}
	addr := net.JoinHostPort(target.Host, strconv.Itoa(target.Port))
	conn, err := (&net.Dialer{Timeout: handshakeWithin}).DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("dial boat sandbox %s at %s: %w", id, addr, err)
	}
	if err := conn.SetDeadline(time.Now().Add(handshakeWithin)); err != nil {
		return nil, errors.Join(err, conn.Close())
	}
	config := &ssh.ClientConfig{
		User:              target.User,
		Auth:              []ssh.AuthMethod{ssh.PublicKeys(signer)},
		HostKeyCallback:   ssh.FixedHostKey(pinned),
		HostKeyAlgorithms: []string{pinned.Type()},
	}
	transport, channels, requests, err := ssh.NewClientConn(conn, addr, config)
	if err != nil {
		return nil, errors.Join(fmt.Errorf("ssh to boat sandbox %s: %w", id, err), conn.Close())
	}
	if err := conn.SetDeadline(time.Time{}); err != nil {
		return nil, errors.Join(err, transport.Close())
	}
	client := ssh.NewClient(transport, channels, requests)
	go keepAlive(client)
	return client, nil
}

func keepAlive(client *ssh.Client) {
	closed := make(chan struct{})
	go func() {
		_ = client.Wait()
		close(closed)
	}()
	ticker := time.NewTicker(keepAliveEvery)
	defer ticker.Stop()
	misses := 0
	for {
		select {
		case <-closed:
			return
		case <-ticker.C:
		}
		answered := make(chan error, 1)
		go func() {
			_, _, err := client.SendRequest("keepalive@openssh.com", true, nil)
			answered <- err
		}()
		select {
		case <-closed:
			return
		case err := <-answered:
			if err != nil {
				_ = client.Close()
				return
			}
			misses = 0
		case <-time.After(keepAliveEvery):
			if misses++; misses == keepAliveMisses {
				_ = client.Close()
				return
			}
		}
	}
}
