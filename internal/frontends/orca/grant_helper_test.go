package orca_test

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	awsconfig "github.com/aws/aws-sdk-go-v2/config"

	"github.com/yasyf/cc-remote/internal/frontends/orca"
)

const testGrantSentinel = "grant-synthetic-bearer-918273"

func newGrantTLSServer(t *testing.T, handler http.Handler) (string, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
		SubjectKeyId:          []byte{1, 2, 3, 4},
		AuthorityKeyId:        []byte{1, 2, 3, 4},
		IPAddresses:           []net.IP{net.IPv4(127, 0, 0, 1), net.IPv6loopback},
		DNSNames:              []string{"localhost"},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(handler)
	srv.TLS = &tls.Config{
		MinVersion: tls.VersionTLS12,
		Certificates: []tls.Certificate{{
			Certificate: [][]byte{der},
			PrivateKey:  key,
		}},
	}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	certFile := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	return srv.URL, certFile
}

func installGrantBox(t *testing.T, baseURL, grant, repo string) (string, string) {
	t.Helper()
	shm := filepath.Join(t.TempDir(), "shm")
	payload, err := json.Marshal(struct {
		URL   string `json:"url"`
		Grant string `json:"grant"`
		Repo  string `json:"repo,omitempty"`
	}{
		URL:   baseURL,
		Grant: grant,
		Repo:  repo,
	})
	if err != nil {
		t.Fatal(err)
	}
	script := strings.ReplaceAll(orca.GrantScript, "/dev/shm/cc-remote", shm)
	assertShellSyntax(t, "grant script", script)
	cmd := exec.Command("sh", "-c", script)
	cmd.Env = isolatedEnv(t.TempDir(), fixturePATH(""))
	cmd.Stdin = bytes.NewReader(payload)
	if err := cmd.Run(); err != nil {
		t.Fatal(safeExecFailure("install grant script", err))
	}
	envBytes := orca.Agent{Kind: orca.AgentClaude}.KeysEnv(orca.Keys{
		Key:   []byte("sk-test"),
		Name:  []byte("Ada Lovelace"),
		Email: []byte("ada@example.test"),
		Grant: true,
	})
	keysEnv := strings.ReplaceAll(string(envBytes), "/dev/shm/cc-remote", shm)
	assertShellSyntax(t, "grant keys env", keysEnv)
	keysFile := filepath.Join(shm, "keys.env")
	if err := os.WriteFile(keysFile, []byte(keysEnv), 0o600); err != nil {
		t.Fatal(err)
	}
	return shm, keysFile
}

func writeJSONError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

func TestGrantAWSRefreshesWithoutCallerAndSurfacesGrantErrors(t *testing.T) {
	var mu sync.Mutex
	calls := 0
	failStatus := 0
	failMsg := ""

	baseURL, certFile := newGrantTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/aws" {
			writeJSONError(w, http.StatusNotFound, "not found")
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+testGrantSentinel {
			writeJSONError(w, http.StatusUnauthorized, "invalid grant")
			return
		}
		mu.Lock()
		calls++
		call := calls
		status := failStatus
		msg := failMsg
		mu.Unlock()
		if status != 0 {
			writeJSONError(w, status, msg)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if call == 1 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Version":         1,
				"AccessKeyId":     "ASIAFIRST00000000001",
				"SecretAccessKey": "secret-first",
				"SessionToken":    "session-first",
				"Expiration":      time.Now().UTC().Add(-time.Second).Format(time.RFC3339),
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"Version":         1,
			"AccessKeyId":     "ASIASECOND0000000002",
			"SecretAccessKey": "secret-second",
			"SessionToken":    "session-second",
			"Expiration":      time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
		})
	}))

	shm, _ := installGrantBox(t, baseURL+"/", testGrantSentinel, "acme/widget")
	info, err := os.Stat(filepath.Join(shm, "credentials.json"))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("credentials.json mode = %v, %v; want 0600", info, err)
	}

	awsConfigPath := filepath.Join(shm, "aws-config")
	t.Setenv("HOME", t.TempDir())
	t.Setenv("AWS_CONFIG_FILE", awsConfigPath)
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", "")
	t.Setenv("AWS_ACCESS_KEY_ID", "")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "")
	t.Setenv("AWS_SESSION_TOKEN", "")
	t.Setenv("AWS_PROFILE", "")
	t.Setenv("AWS_DEFAULT_PROFILE", "")
	t.Setenv("AWS_WEB_IDENTITY_TOKEN_FILE", "")
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	t.Setenv("SSL_CERT_FILE", certFile)

	cfg, err := awsconfig.LoadDefaultConfig(t.Context())
	if err != nil {
		t.Fatalf("LoadDefaultConfig = %v", err)
	}
	first, err := cfg.Credentials.Retrieve(t.Context())
	if err != nil || first.AccessKeyID != "ASIAFIRST00000000001" || first.SessionToken != "session-first" {
		t.Fatalf("first Retrieve = %+v, %v; want ASIAFIRST00000000001", first, err)
	}
	second, err := cfg.Credentials.Retrieve(t.Context())
	if err != nil || second.AccessKeyID != "ASIASECOND0000000002" || second.SessionToken != "session-second" {
		t.Fatalf("refreshed Retrieve = %+v, %v; want ASIASECOND0000000002", second, err)
	}
	cached, err := cfg.Credentials.Retrieve(t.Context())
	if err != nil || cached.AccessKeyID != "ASIASECOND0000000002" {
		t.Fatalf("cached Retrieve = %+v, %v; want ASIASECOND0000000002", cached, err)
	}
	mu.Lock()
	gotCalls := calls
	failStatus = http.StatusUnauthorized
	failMsg = "grant expired"
	mu.Unlock()
	if gotCalls != 2 {
		t.Fatalf("POST /aws calls = %d, want 2 (initial + automatic refresh, then cached)", gotCalls)
	}

	freshCfg, err := awsconfig.LoadDefaultConfig(t.Context())
	if err != nil {
		t.Fatalf("LoadDefaultConfig for error case = %v", err)
	}
	if _, err := freshCfg.Credentials.Retrieve(t.Context()); err == nil {
		t.Fatal("Retrieve with expired grant succeeded; want error")
	}

	rawConfig, err := os.ReadFile(awsConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	var processCmd string
	for line := range strings.SplitSeq(string(rawConfig), "\n") {
		if rest, ok := strings.CutPrefix(line, "credential_process = "); ok {
			processCmd = rest
		}
	}
	if processCmd == "" {
		t.Fatalf("aws-config lacks credential_process line: %q", string(rawConfig))
	}
	run := exec.Command("sh", "-c", processCmd)
	run.Env = isolatedEnv(t.TempDir(), fixturePATH(""), "SSL_CERT_FILE="+certFile)
	var stdout, stderr bytes.Buffer
	run.Stdout, run.Stderr = &stdout, &stderr
	if err := run.Run(); err == nil {
		t.Fatal("credential_process with expired grant exited 0; want non-zero")
	}
	if stdout.Len() != 0 {
		t.Errorf("credential_process stdout on error = %q; want empty", stdout.String())
	}
	if !strings.Contains(stderr.String(), "HTTP 401") || !strings.Contains(stderr.String(), "grant expired") {
		t.Errorf("credential_process stderr = %q; want HTTP 401 and grant expired", stderr.String())
	}
	if strings.Contains(stderr.String(), testGrantSentinel) || strings.Contains(stdout.String(), testGrantSentinel) {
		t.Error("credential_process output disclosed the grant")
	}
}

func TestGrantGitPassesRepoRefreshesAndAbortsOnGrantErrors(t *testing.T) {
	var mu sync.Mutex
	var repos []string
	tokens := []string{"ghs-git-first", "ghs-git-second"}
	expiry := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	failStatus := 0
	failMsg := ""

	baseURL, certFile := newGrantTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/github" {
			writeJSONError(w, http.StatusNotFound, "not found")
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+testGrantSentinel {
			writeJSONError(w, http.StatusUnauthorized, "invalid grant")
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "bad body")
			return
		}
		dec := json.NewDecoder(bytes.NewReader(body))
		dec.DisallowUnknownFields()
		var req struct {
			Repo string `json:"repo"`
		}
		if err := dec.Decode(&req); err != nil || req.Repo == "" {
			writeJSONError(w, http.StatusBadRequest, "invalid json")
			return
		}
		mu.Lock()
		repos = append(repos, req.Repo)
		idx := len(repos) - 1
		status := failStatus
		msg := failMsg
		mu.Unlock()
		if status != 0 {
			writeJSONError(w, status, msg)
			return
		}
		tok := tokens[min(idx, len(tokens)-1)]
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{
			"token":      tok,
			"expires_at": expiry.Format(time.RFC3339),
		})
	}))

	_, keysFile := installGrantBox(t, baseURL, testGrantSentinel, "acme/default")
	home := t.TempDir()
	runGit := func(subcmd, stdin string) (string, string, error) {
		cmd := exec.Command("sh", "-c", ". "+keysFile+" && git credential "+subcmd)
		cmd.Env = isolatedEnv(home, fixturePATH(""),
			"SSL_CERT_FILE="+certFile,
			"GIT_CONFIG_NOSYSTEM=1",
			"GIT_CONFIG_GLOBAL="+filepath.Join(home, "empty-gitconfig"),
			"GH_TOKEN=stale-gh-token",
		)
		cmd.Stdin = strings.NewReader(stdin)
		var out, errBuf bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &errBuf
		err := cmd.Run()
		return out.String(), errBuf.String(), err
	}

	out, errOut, err := runGit("fill", "protocol=https\nhost=github.com\npath=acme/widget.git\n\n")
	if err != nil {
		t.Fatalf("first git credential fill failed (%v): stderr=%q", err, errOut)
	}
	wantExpiry := "password_expiry_utc=" + strconv.FormatInt(expiry.Unix(), 10)
	if !strings.Contains(out, "username=x-access-token\n") || !strings.Contains(out, "password=ghs-git-first\n") || !strings.Contains(out, wantExpiry+"\n") {
		t.Fatalf("first git credential fill output = %q; want username, ghs-git-first, and %s", out, wantExpiry)
	}

	out, errOut, err = runGit("fill", "protocol=https\nhost=github.com\npath=other/service.git\n\n")
	if err != nil {
		t.Fatalf("second git credential fill failed (%v): stderr=%q", err, errOut)
	}
	if !strings.Contains(out, "password=ghs-git-second\n") {
		t.Fatalf("second git credential fill output = %q; want refreshed ghs-git-second", out)
	}

	for _, op := range []string{"approve", "reject"} {
		if _, errOut, err := runGit(op, "protocol=https\nhost=github.com\npath=acme/widget.git\nusername=x-access-token\npassword=ghs-git-second\n\n"); err != nil {
			t.Fatalf("git credential %s failed (%v): stderr=%q", op, err, errOut)
		}
	}

	mu.Lock()
	gotRepos := append([]string(nil), repos...)
	mu.Unlock()
	if len(gotRepos) != 2 || gotRepos[0] != "acme/widget" || gotRepos[1] != "other/service" {
		t.Fatalf("POST /github repos = %v; want [acme/widget other/service]", gotRepos)
	}

	for _, tt := range []struct {
		name       string
		status     int
		msg        string
		wantStatus string
	}{
		{"expired grant", http.StatusUnauthorized, "grant expired", "HTTP 401"},
		{"repo mismatch", http.StatusForbidden, "repo does not match grant", "HTTP 403"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			mu.Lock()
			failStatus = tt.status
			failMsg = tt.msg
			mu.Unlock()
			out, errOut, err := runGit("fill", "protocol=https\nhost=github.com\npath=forbidden/repo.git\n\n")
			if err == nil {
				t.Fatalf("git credential fill succeeded on %s; want non-zero exit", tt.name)
			}
			if !strings.Contains(errOut, tt.wantStatus) || !strings.Contains(errOut, tt.msg) {
				t.Errorf("stderr = %q; want %s and %q", errOut, tt.wantStatus, tt.msg)
			}
			if strings.Contains(out, "password=") {
				t.Errorf("stdout on failure contained password: %q", out)
			}
			if strings.Contains(errOut, testGrantSentinel) || strings.Contains(out, testGrantSentinel) {
				t.Error("git credential output disclosed the grant")
			}
		})
	}
}

func TestGrantGHResolvesRepoChainsWrapperRefreshesAndSurfacesErrors(t *testing.T) {
	var mu sync.Mutex
	var repos []string
	failStatus := 0
	failMsg := ""

	baseURL, certFile := newGrantTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/github" {
			writeJSONError(w, http.StatusNotFound, "not found")
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+testGrantSentinel {
			writeJSONError(w, http.StatusUnauthorized, "invalid grant")
			return
		}
		var req struct {
			Repo string `json:"repo"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Repo == "" {
			writeJSONError(w, http.StatusBadRequest, "invalid json")
			return
		}
		mu.Lock()
		repos = append(repos, req.Repo)
		seq := len(repos)
		status := failStatus
		msg := failMsg
		mu.Unlock()
		if status != 0 {
			writeJSONError(w, status, msg)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{
			"token":      "ghs-gh-" + strconv.Itoa(seq),
			"expires_at": time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
		})
	}))

	_, keysFile := installGrantBox(t, baseURL, testGrantSentinel, "acme/default")

	fakeBin := t.TempDir()
	realLog := filepath.Join(t.TempDir(), "gh-real.log")
	if err := os.WriteFile(filepath.Join(fakeBin, "gh"), []byte("#!/bin/sh\nexec \"$0.real\" \"$@\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fakeBin, "gh.real"), []byte("#!/bin/sh\nprintf '%s\\n' \"$*\" >> '"+realLog+"'\nprintf '%s|%s\\n' \"${GH_TOKEN-unset}\" \"$*\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}

	home := t.TempDir()
	checkout := t.TempDir()
	gitInit := exec.Command("sh", "-c", "git init -q && git remote add origin https://github.com/acme/checkout.git")
	gitInit.Dir = checkout
	gitInit.Env = isolatedEnv(home, fixturePATH(""), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+filepath.Join(home, "empty-gitconfig"))
	if out, err := gitInit.CombinedOutput(); err != nil {
		t.Fatalf("git init failed (%v): %s", err, out)
	}
	outside := t.TempDir()

	runGH := func(dir, args string, extraEnv ...string) (string, string, error) {
		cmd := exec.Command("sh", "-c", ". "+keysFile+" && gh "+args)
		cmd.Dir = dir
		env := append([]string{
			"SSL_CERT_FILE=" + certFile,
			"GH_TOKEN=stale-ambient-token",
			"GITHUB_TOKEN=stale-ambient-github-token",
			"GIT_CONFIG_NOSYSTEM=1",
			"GIT_CONFIG_GLOBAL=" + filepath.Join(home, "empty-gitconfig"),
		}, extraEnv...)
		cmd.Env = isolatedEnv(home, fixturePATH(fakeBin), env...)
		var out, errBuf bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &errBuf
		err := cmd.Run()
		return strings.TrimSpace(out.String()), errBuf.String(), err
	}

	out, errOut, err := runGH(checkout, "pr list")
	if err != nil || out != "ghs-gh-1|pr list" {
		t.Fatalf("gh pr list in checkout = %q, stderr=%q, err=%v; want ghs-gh-1|pr list", out, errOut, err)
	}
	out, errOut, err = runGH(checkout, "pr view 42 -R other/repo")
	if err != nil || out != "ghs-gh-2|pr view 42 -R other/repo" {
		t.Fatalf("gh -R = %q, stderr=%q, err=%v; want ghs-gh-2|pr view 42 -R other/repo", out, errOut, err)
	}
	out, errOut, err = runGH(checkout, "pr list", "GH_REPO=env/repo")
	if err != nil || out != "ghs-gh-3|pr list" {
		t.Fatalf("gh with GH_REPO = %q, stderr=%q, err=%v; want ghs-gh-3|pr list", out, errOut, err)
	}
	out, errOut, err = runGH(outside, "api repos/api/target/pulls")
	if err != nil || out != "ghs-gh-4|api repos/api/target/pulls" {
		t.Fatalf("gh api = %q, stderr=%q, err=%v; want ghs-gh-4|api repos/api/target/pulls", out, errOut, err)
	}
	out, errOut, err = runGH(outside, "pr list")
	if err != nil || out != "ghs-gh-5|pr list" {
		t.Fatalf("gh outside git checkout = %q, stderr=%q, err=%v; want ghs-gh-5|pr list", out, errOut, err)
	}
	out, errOut, err = runGH(outside, "--version")
	if err != nil || out != "unset|--version" {
		t.Fatalf("gh --version = %q, stderr=%q, err=%v; want passthrough with unset GH_TOKEN", out, errOut, err)
	}

	mu.Lock()
	gotRepos := append([]string(nil), repos...)
	mu.Unlock()
	wantRepos := []string{"acme/checkout", "other/repo", "env/repo", "api/target", "acme/default"}
	if strings.Join(gotRepos, ",") != strings.Join(wantRepos, ",") {
		t.Fatalf("POST /github repos = %v; want %v", gotRepos, wantRepos)
	}

	beforeLog, err := os.ReadFile(realLog)
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name       string
		status     int
		msg        string
		wantStatus string
	}{
		{"expired grant", http.StatusUnauthorized, "grant expired", "HTTP 401"},
		{"repo mismatch", http.StatusForbidden, "repo does not match grant", "HTTP 403"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			mu.Lock()
			failStatus = tt.status
			failMsg = tt.msg
			mu.Unlock()
			out, errOut, err := runGH(checkout, "pr list -R forbidden/repo")
			if err == nil {
				t.Fatalf("gh succeeded on %s; want non-zero exit", tt.name)
			}
			if !strings.Contains(errOut, tt.wantStatus) || !strings.Contains(errOut, tt.msg) {
				t.Errorf("stderr = %q; want %s and %q", errOut, tt.wantStatus, tt.msg)
			}
			if strings.Contains(errOut, testGrantSentinel) || strings.Contains(out, testGrantSentinel) {
				t.Error("gh wrapper output disclosed the grant")
			}
		})
	}
	afterLog, err := os.ReadFile(realLog)
	if err != nil {
		t.Fatal(err)
	}
	if string(afterLog) != string(beforeLog) {
		t.Errorf("gh.real was invoked despite credential service errors")
	}
}
