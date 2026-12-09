package boat

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/yasyf/cc-remote/internal/providers"
)

const (
	reconnectDelay     = 250 * time.Millisecond
	faultDelay         = 5 * time.Second
	maxAttachFaults    = 120
	maxStartingRetries = 12
	killTimeout        = 10 * time.Second
)

const execWrapper = `import base64, os, selectors, subprocess, sys
try:
    child = subprocess.Popen(sys.argv[2:], stdin=None if sys.argv[1] == "1" else subprocess.DEVNULL, stdout=subprocess.PIPE, stderr=subprocess.PIPE)
except OSError as err:
    msg = base64.b64encode(("cc-remote: cannot start command: %s\n" % err).encode()) + b"\n"
    os.write(2, msg)
    sys.exit(127)
sel = selectors.DefaultSelector()
sel.register(child.stdout, selectors.EVENT_READ, 1)
sel.register(child.stderr, selectors.EVENT_READ, 2)
def emit(fd, chunk):
    out = base64.b64encode(chunk) + b"\n"
    view = memoryview(out)
    while view:
        view = view[os.write(fd, view):]
while sel.get_map():
    for key, _ in sel.select():
        chunk = os.read(key.fd, 65536)
        if chunk:
            emit(key.data, chunk)
        else:
            sel.unregister(key.fileobj)
code = child.wait()
sys.exit(code if code >= 0 else 128 - code)
`

type attachFault struct {
	code    string
	message string
}

func (e *attachFault) Error() string {
	return fmt.Sprintf("boat attach error (%s): %s", e.code, e.message)
}

type commandRequest struct {
	Command  string `json:"command"`
	Detached bool   `json:"detached,omitempty"`
}

type commandStartedResponse struct {
	ProcessID int `json:"processId"`
}

type fileURLRequest struct {
	Path string `json:"path"`
}

type fileURLResponse struct {
	URL    string `json:"url"`
	Method string `json:"method"`
	Path   string `json:"path"`
}

type commandAttachFrame struct {
	Type         string `json:"type"`
	ProcessID    int    `json:"processId"`
	Data         string `json:"data"`
	NextOffset   int    `json:"nextOffset"`
	StdoutOffset int    `json:"stdoutOffset"`
	StderrOffset int    `json:"stderrOffset"`
	Status       string `json:"status"`
	ExitCode     *int   `json:"exitCode"`
	Signal       string `json:"signal"`
	Error        string `json:"error"`
	Message      string `json:"message"`
}

func (p *Provider) Exec(ctx context.Context, id string, cmd []string, stdin io.Reader) (providers.Result, error) {
	if len(cmd) == 0 {
		return providers.Result{}, errors.New("boat exec requires a command")
	}
	hasIn := "0"
	if stdin != nil {
		hasIn = "1"
	}
	argv := make([]string, 0, len(cmd)+6)
	argv = append(argv, "python3", "-I", "-S", "-c", execWrapper, hasIn)
	argv = append(argv, cmd...)
	var outBuf, errBuf bytes.Buffer
	code, err := p.runDetached(ctx, id, argv, stdin, &outBuf, &errBuf)
	if err != nil {
		return providers.Result{}, err
	}
	stdout, err := decodeBase64Lines(outBuf.Bytes())
	if err != nil {
		return providers.Result{}, fmt.Errorf("boat exec stdout decode: %w", err)
	}
	stderr, err := decodeBase64Lines(errBuf.Bytes())
	if err != nil {
		return providers.Result{}, fmt.Errorf("boat exec stderr decode: %w", err)
	}
	return providers.Result{Stdout: stdout, Stderr: stderr, ExitCode: code}, nil
}

func (p *Provider) Stream(ctx context.Context, id string, cmd []string, stdin io.Reader, stdout io.Writer) (providers.Result, error) {
	if stdout == nil {
		return p.Exec(ctx, id, cmd, stdin)
	}
	var errBuf bytes.Buffer
	code, err := p.runDetached(ctx, id, cmd, stdin, stdout, &errBuf)
	if err != nil {
		return providers.Result{}, err
	}
	return providers.Result{Stderr: errBuf.Bytes(), ExitCode: code}, nil
}

func (p *Provider) runDetached(ctx context.Context, id string, cmd []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	pid, err := p.Detach(ctx, id, cmd, stdin)
	if err != nil {
		return 0, err
	}
	code, err := p.attach(ctx, id, pid, 0, stdout, stderr)
	if err != nil && ctx.Err() != nil {
		killCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), killTimeout)
		defer cancel()
		_ = p.Kill(killCtx, id, pid)
		return 0, ctx.Err()
	}
	return code, err
}

func (p *Provider) Detach(ctx context.Context, id string, cmd []string, stdin io.Reader) (string, error) {
	if len(cmd) == 0 {
		return "", errors.New("boat command requires argv")
	}
	stdinPath, err := p.uploadStdin(ctx, id, stdin)
	if err != nil {
		return "", err
	}
	command := providers.ShellQuote(cmd...)
	if stdinPath != "" {
		quoted := providers.ShellQuote(stdinPath)
		command = fmt.Sprintf("exec < %s && rm -f %s && exec %s", quoted, quoted, command)
	}
	req := commandRequest{Command: command, Detached: true}
	var started commandStartedResponse
	for attempt := 0; attempt <= maxStartingRetries; attempt++ {
		err = p.doJSON(ctx, http.MethodPost, "/sandboxes/"+url.PathEscape(id)+"/commands", nil, req, &started)
		if !isRetryableStart(err) || attempt == maxStartingRetries {
			break
		}
		if sleepErr := p.sleep(ctx, pollInterval); sleepErr != nil {
			err = sleepErr
			break
		}
	}
	if err != nil {
		p.cleanupFile(ctx, id, stdinPath)
		return "", mapSandboxNotFound(id, "detach command", err)
	}
	if started.ProcessID <= 0 {
		p.cleanupFile(ctx, id, stdinPath)
		return "", fmt.Errorf("boat sandbox %s detached command returned no processId", id)
	}
	return strconv.Itoa(started.ProcessID), nil
}

func (p *Provider) uploadStdin(ctx context.Context, id string, stdin io.Reader) (string, error) {
	if stdin == nil {
		return "", nil
	}
	knownLen := int64(-1)
	if sized, ok := stdin.(interface{ Len() int }); ok {
		knownLen = int64(sized.Len())
		if knownLen == 0 {
			return "", nil
		}
	}
	var first [1]byte
	n, err := io.ReadFull(stdin, first[:])
	if errors.Is(err, io.EOF) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	target := "/tmp/cc-remote-stdin-" + idempotencyKey()
	var upload fileURLResponse
	for attempt := 0; attempt <= maxStartingRetries; attempt++ {
		err = p.doJSON(ctx, http.MethodPost, "/sandboxes/"+url.PathEscape(id)+"/files/upload-url", nil, fileURLRequest{Path: target}, &upload)
		if !isRetryableStart(err) || attempt == maxStartingRetries {
			break
		}
		if sleepErr := p.sleep(ctx, pollInterval); sleepErr != nil {
			return "", sleepErr
		}
	}
	if err != nil {
		return "", mapSandboxNotFound(id, "upload stdin url", err)
	}
	parsed, err := url.Parse(upload.URL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return "", fmt.Errorf("boat sandbox %s upload-url returned invalid url %q", id, upload.URL)
	}
	method := cmp.Or(upload.Method, http.MethodPut)
	req, err := http.NewRequestWithContext(ctx, method, parsed.String(), io.MultiReader(bytes.NewReader(first[:n]), stdin))
	if err != nil {
		return "", err
	}
	if knownLen >= 0 {
		req.ContentLength = knownLen
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	resp, err := p.Client.Do(req)
	if err != nil {
		return "", fmt.Errorf("boat upload stdin on %s: %w", id, err)
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	_ = resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("boat upload stdin on %s: %w", id, parseStatusError(resp.StatusCode, raw))
	}
	return cmp.Or(upload.Path, target), nil
}

func (p *Provider) cleanupFile(ctx context.Context, id, path string) {
	if path == "" {
		return
	}
	cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), killTimeout)
	defer cancel()
	query := url.Values{"path": {path}}
	_ = p.doJSON(cleanCtx, http.MethodDelete, "/sandboxes/"+url.PathEscape(id)+"/files?"+query.Encode(), nil, nil, nil)
}

func (p *Provider) Attach(ctx context.Context, id, pid string, offset int, stdout io.Writer) (int, error) {
	return p.attach(ctx, id, pid, offset, stdout, stdout)
}

func (p *Provider) attach(ctx context.Context, id, pid string, offset int, stdout, stderr io.Writer) (int, error) {
	if offset < 0 {
		return 0, fmt.Errorf("boat attach offset %d must be non-negative", offset)
	}
	stdoutOffset, stderrOffset, faults := offset, 0, 0
	for {
		query := url.Values{
			"stdoutOffset": {strconv.Itoa(stdoutOffset)},
			"stderrOffset": {strconv.Itoa(stderrOffset)},
		}
		path := "/sandboxes/" + url.PathEscape(id) + "/commands/" + url.PathEscape(pid) + "/stream?" + query.Encode()
		resp, err := p.doStream(ctx, http.MethodGet, path, nil, nil)
		if err != nil {
			if ctx.Err() != nil {
				return 0, ctx.Err()
			}
			if isRecoverableAttachError(err) {
				if sleepErr := p.sleep(ctx, reconnectDelay); sleepErr != nil {
					return 0, sleepErr
				}
				continue
			}
			return 0, mapSandboxNotFound(id, "attach command "+pid, err)
		}
		read := stdoutOffset + stderrOffset
		code, done, planned, streamErr := readAttachStream(resp.Body, &stdoutOffset, &stderrOffset, stdout, stderr)
		_ = resp.Body.Close()
		if done {
			return code, nil
		}
		if stdoutOffset+stderrOffset > read {
			faults = 0
		}
		if fault := (*attachFault)(nil); errors.As(streamErr, &fault) && faults < maxAttachFaults {
			faults++
			if err := p.sleep(ctx, faultDelay); err != nil {
				return 0, err
			}
			continue
		}
		if streamErr != nil {
			return 0, streamErr
		}
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		if !planned {
			if err := p.sleep(ctx, reconnectDelay); err != nil {
				return 0, err
			}
		}
	}
}

func isRecoverableAttachError(err error) bool {
	var transport *transportError
	if errors.As(err, &transport) {
		return true
	}
	var status *StatusError
	return errors.As(err, &status) && (status.Status >= http.StatusInternalServerError || isRetryableStart(err))
}

func readAttachStream(body io.Reader, stdoutOffset, stderrOffset *int, stdout, stderr io.Writer) (int, bool, bool, error) {
	reader := bufio.NewReader(body)
	for {
		line, readErr := reader.ReadBytes('\n')
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 {
			var frame commandAttachFrame
			if err := json.Unmarshal(trimmed, &frame); err != nil {
				if readErr != nil {
					return 0, false, false, nil
				}
				return 0, false, false, fmt.Errorf("decode boat attach frame: %w", err)
			}
			switch frame.Type {
			case "attached", "heartbeat":
			case "stdout":
				if stdout != nil && len(frame.Data) > 0 {
					if _, err := io.WriteString(stdout, frame.Data); err != nil {
						return 0, false, false, err
					}
				}
				if frame.NextOffset > *stdoutOffset {
					*stdoutOffset = frame.NextOffset
				} else {
					*stdoutOffset += len(frame.Data)
				}
			case "stderr":
				if stderr != nil && len(frame.Data) > 0 {
					if _, err := io.WriteString(stderr, frame.Data); err != nil {
						return 0, false, false, err
					}
				}
				if frame.NextOffset > *stderrOffset {
					*stderrOffset = frame.NextOffset
				} else {
					*stderrOffset += len(frame.Data)
				}
			case "reconnect":
				if frame.StdoutOffset > *stdoutOffset {
					*stdoutOffset = frame.StdoutOffset
				}
				if frame.StderrOffset > *stderrOffset {
					*stderrOffset = frame.StderrOffset
				}
				return 0, false, true, nil
			case "exit":
				if frame.Status == "lost" {
					return 0, false, false, errors.New("boat detached command was lost")
				}
				if frame.ExitCode != nil {
					return *frame.ExitCode, true, false, nil
				}
				if frame.Signal != "" {
					return 128, true, false, nil
				}
				return 0, true, false, nil
			case "error":
				return 0, false, false, &attachFault{code: frame.Error, message: frame.Message}
			}
		}
		if readErr != nil {
			return 0, false, false, nil
		}
	}
}

func (p *Provider) Kill(ctx context.Context, id, pid string) error {
	err := p.doJSON(ctx, http.MethodDelete, "/sandboxes/"+url.PathEscape(id)+"/commands/"+url.PathEscape(pid), nil, nil, nil)
	return mapSandboxNotFound(id, "kill command "+pid, err)
}

func decodeBase64Lines(raw []byte) ([]byte, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var out []byte
	for line := range bytes.SplitSeq(raw, []byte{'\n'}) {
		if len(line) == 0 {
			continue
		}
		decoded, err := base64.StdEncoding.DecodeString(string(line))
		if err != nil {
			return nil, fmt.Errorf("%w (raw %q)", err, strings.TrimSpace(string(raw)))
		}
		out = append(out, decoded...)
	}
	return out, nil
}

func isRetryableStart(err error) bool {
	var status *StatusError
	return errors.As(err, &status) && status.Status == http.StatusConflict && status.Code == "boat_starting"
}

func mapSandboxNotFound(id, action string, err error) error {
	if err == nil {
		return nil
	}
	var status *StatusError
	if errors.As(err, &status) && status.Status == http.StatusNotFound {
		return fmt.Errorf("boat sandbox %s: %w", id, providers.ErrNotFound)
	}
	return fmt.Errorf("boat %s on %s: %w", action, id, err)
}
