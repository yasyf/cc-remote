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
	"sync/atomic"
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

func (e *attachFault) Unwrap() error { return providers.ErrDetachedLost }

type commandRequest struct {
	Command  string `json:"command"`
	Detached bool   `json:"detached,omitempty"`
}

type commandStartedResponse struct {
	ProcessID int `json:"processId"`
}

type commandStatusResponse struct {
	ProcessID        int    `json:"processId"`
	Status           string `json:"status"`
	Running          bool   `json:"running"`
	ExitCode         *int   `json:"exitCode"`
	Signal           string `json:"signal"`
	OOMKilled        bool   `json:"oomKilled"`
	StdoutNextOffset int    `json:"stdoutNextOffset"`
	StderrNextOffset int    `json:"stderrNextOffset"`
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
	exit, err := p.attach(ctx, id, pid, 0, writeChunk(stdout), writeChunk(stderr))
	if err != nil && ctx.Err() != nil {
		killCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), killTimeout)
		defer cancel()
		_ = p.Kill(killCtx, id, pid)
		return 0, ctx.Err()
	}
	if err != nil {
		return 0, err
	}
	return exitCodeOf(exit), nil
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
	retries := 0
	for {
		err = p.doJSON(ctx, http.MethodPost, "/sandboxes/"+url.PathEscape(id)+"/commands", nil, req, &started)
		if err == nil {
			break
		}
		if err = p.awaitStart(ctx, err, &retries); err != nil {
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
	body, start, size, err := prepareStdin(stdin)
	if err != nil || size <= 0 {
		return "", err
	}
	target := "/tmp/cc-remote-stdin-" + idempotencyKey()
	var upload fileURLResponse
	retries := 0
	for {
		err = p.doJSON(ctx, http.MethodPost, "/sandboxes/"+url.PathEscape(id)+"/files/upload-url", nil, fileURLRequest{Path: target}, &upload)
		if err == nil {
			break
		}
		if err = p.awaitStart(ctx, err, &retries); err != nil {
			break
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
	open := func() io.ReadCloser {
		return io.NopCloser(io.NewSectionReader(body, start, size))
	}
	for {
		req, reqErr := http.NewRequestWithContext(ctx, method, parsed.String(), open())
		if reqErr != nil {
			return "", reqErr
		}
		req.ContentLength = size
		req.GetBody = func() (io.ReadCloser, error) { return open(), nil }
		req.Header.Set("Content-Type", "application/octet-stream")
		resp, doErr := p.Client.Do(req)
		if doErr != nil {
			return "", fmt.Errorf("boat upload stdin on %s: %w", id, doErr)
		}
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		_ = resp.Body.Close()
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return cmp.Or(upload.Path, target), nil
		}
		statusErr := parseStatusError(resp.StatusCode, raw)
		countRestoring(ctx, statusErr)
		if err := p.awaitStart(ctx, statusErr, &retries); err != nil {
			return "", fmt.Errorf("boat upload stdin on %s: %w", id, err)
		}
	}
}

func (p *Provider) awaitStart(ctx context.Context, err error, retries *int) error {
	if _, bounded := ctx.Deadline(); !bounded || !isRestoring(err) {
		if !isRetryableStart(err) || *retries == maxStartingRetries {
			return err
		}
		*retries++
	}
	if sleepErr := p.sleep(ctx, pollInterval); sleepErr != nil {
		return fmt.Errorf("%w: %w", sleepErr, err)
	}
	return nil
}

func prepareStdin(stdin io.Reader) (io.ReaderAt, int64, int64, error) {
	if stdin == nil {
		return nil, 0, 0, nil
	}
	if ra, ok := stdin.(io.ReaderAt); ok {
		if rs, ok := stdin.(io.ReadSeeker); ok {
			if start, err := rs.Seek(0, io.SeekCurrent); err == nil {
				if end, err := rs.Seek(0, io.SeekEnd); err == nil {
					if _, err := rs.Seek(start, io.SeekStart); err == nil {
						return ra, start, end - start, nil
					}
				}
			}
		}
	}
	data, err := io.ReadAll(stdin)
	if err != nil {
		return nil, 0, 0, err
	}
	return bytes.NewReader(data), 0, int64(len(data)), nil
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
	sink := writeChunk(stdout)
	exit, err := p.attach(ctx, id, pid, offset, sink, sink)
	if err != nil {
		return 0, err
	}
	return exitCodeOf(exit), nil
}

func (p *Provider) Follow(ctx context.Context, id, pid string, offset int, onChunk func(providers.DetachedChunk) error) (providers.DetachedExit, error) {
	emit := func(data string, nextOffset int) error {
		if onChunk == nil || len(data) == 0 {
			return nil
		}
		return onChunk(providers.DetachedChunk{Data: data, Offset: nextOffset})
	}
	return p.attach(ctx, id, pid, offset, emit, emit)
}

func (p *Provider) Status(ctx context.Context, id, pid string) (providers.DetachedStatus, error) {
	path := "/sandboxes/" + url.PathEscape(id) + "/commands/" + url.PathEscape(pid) + "?tailBytes=1"
	var out commandStatusResponse
	if err := p.doJSON(ctx, http.MethodGet, path, nil, nil, &out); err != nil {
		return providers.DetachedStatus{}, mapDetachedError(id, "status command "+pid, err)
	}
	var state providers.DetachedState
	switch out.Status {
	case "running":
		state = providers.DetachedRunning
	case "exited":
		state = providers.DetachedExited
	case "lost":
		state = providers.DetachedLost
	default:
		return providers.DetachedStatus{}, fmt.Errorf("boat status command %s on %s: unexpected status %q", pid, id, out.Status)
	}
	return providers.DetachedStatus{
		State:     state,
		ExitCode:  out.ExitCode,
		Signal:    out.Signal,
		OOMKilled: out.OOMKilled,
		Offset:    out.StdoutNextOffset,
	}, nil
}

func writeChunk(dst io.Writer) func(string, int) error {
	if dst == nil {
		return nil
	}
	return func(data string, _ int) error {
		_, err := io.WriteString(dst, data)
		return err
	}
}

func exitCodeOf(exit providers.DetachedExit) int {
	if exit.ExitCode != nil {
		return *exit.ExitCode
	}
	if exit.Signal != "" {
		return 128
	}
	return 0
}

func (p *Provider) attach(ctx context.Context, id, pid string, offset int, onOut, onErr func(string, int) error) (providers.DetachedExit, error) {
	if offset < 0 {
		return providers.DetachedExit{}, fmt.Errorf("boat attach offset %d must be non-negative", offset)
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
				return providers.DetachedExit{}, ctx.Err()
			}
			if isRecoverableAttachError(err) {
				if sleepErr := p.sleep(ctx, reconnectDelay); sleepErr != nil {
					return providers.DetachedExit{}, sleepErr
				}
				continue
			}
			return providers.DetachedExit{}, mapDetachedError(id, "attach command "+pid, err)
		}
		read := stdoutOffset + stderrOffset
		exit, done, planned, streamErr := readAttachStream(resp.Body, &stdoutOffset, &stderrOffset, onOut, onErr)
		_ = resp.Body.Close()
		if done {
			return exit, nil
		}
		if stdoutOffset+stderrOffset > read {
			faults = 0
		}
		if fault := (*attachFault)(nil); errors.As(streamErr, &fault) && faults < maxAttachFaults {
			faults++
			if err := p.sleep(ctx, faultDelay); err != nil {
				return providers.DetachedExit{}, err
			}
			continue
		}
		if streamErr != nil {
			return providers.DetachedExit{}, streamErr
		}
		if ctx.Err() != nil {
			return providers.DetachedExit{}, ctx.Err()
		}
		if !planned {
			if err := p.sleep(ctx, reconnectDelay); err != nil {
				return providers.DetachedExit{}, err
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

func readAttachStream(body io.Reader, stdoutOffset, stderrOffset *int, onOut, onErr func(string, int) error) (providers.DetachedExit, bool, bool, error) {
	reader := bufio.NewReader(body)
	for {
		line, readErr := reader.ReadBytes('\n')
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 {
			var frame commandAttachFrame
			if err := json.Unmarshal(trimmed, &frame); err != nil {
				if readErr != nil {
					return providers.DetachedExit{}, false, false, nil
				}
				return providers.DetachedExit{}, false, false, fmt.Errorf("decode boat attach frame: %w", err)
			}
			switch frame.Type {
			case "attached", "heartbeat":
			case "stdout":
				if frame.NextOffset > *stdoutOffset {
					*stdoutOffset = frame.NextOffset
				} else {
					*stdoutOffset += len(frame.Data)
				}
				if onOut != nil && len(frame.Data) > 0 {
					if err := onOut(frame.Data, *stdoutOffset); err != nil {
						return providers.DetachedExit{}, false, false, err
					}
				}
			case "stderr":
				if frame.NextOffset > *stderrOffset {
					*stderrOffset = frame.NextOffset
				} else {
					*stderrOffset += len(frame.Data)
				}
				if onErr != nil && len(frame.Data) > 0 {
					if err := onErr(frame.Data, *stdoutOffset); err != nil {
						return providers.DetachedExit{}, false, false, err
					}
				}
			case "reconnect":
				if frame.StdoutOffset > *stdoutOffset {
					*stdoutOffset = frame.StdoutOffset
				}
				if frame.StderrOffset > *stderrOffset {
					*stderrOffset = frame.StderrOffset
				}
				return providers.DetachedExit{}, false, true, nil
			case "exit":
				if frame.StdoutOffset > *stdoutOffset {
					*stdoutOffset = frame.StdoutOffset
				}
				if frame.StderrOffset > *stderrOffset {
					*stderrOffset = frame.StderrOffset
				}
				if frame.Status == "lost" {
					return providers.DetachedExit{}, false, false, fmt.Errorf("boat detached command was lost: %w", providers.ErrDetachedLost)
				}
				return providers.DetachedExit{
					ExitCode: frame.ExitCode,
					Signal:   frame.Signal,
					Offset:   *stdoutOffset,
				}, true, false, nil
			case "error":
				return providers.DetachedExit{}, false, false, &attachFault{code: frame.Error, message: frame.Message}
			}
		}
		if readErr != nil {
			return providers.DetachedExit{}, false, false, nil
		}
	}
}

func (p *Provider) Kill(ctx context.Context, id, pid string) error {
	err := p.doJSON(ctx, http.MethodDelete, "/sandboxes/"+url.PathEscape(id)+"/commands/"+url.PathEscape(pid), nil, nil, nil)
	return mapDetachedError(id, "kill command "+pid, err)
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
	return isRestoring(err) || errors.As(err, &status) && status.Status == http.StatusConflict && status.Code == "boat_starting"
}

func isRestoring(err error) bool {
	var status *StatusError
	return errors.As(err, &status) && status.Status == http.StatusConflict && status.Code == "" && strings.Contains(strings.ToLower(status.Message), "box is restoring")
}

type restoringKey struct{}

func WithRestoringCount(ctx context.Context, replies *atomic.Int64) context.Context {
	return context.WithValue(ctx, restoringKey{}, replies)
}

func countRestoring(ctx context.Context, err error) {
	if replies, ok := ctx.Value(restoringKey{}).(*atomic.Int64); ok && isRestoring(err) {
		replies.Add(1)
	}
}

func isSandboxNotReady(err error) bool {
	var status *StatusError
	return errors.As(err, &status) && status.Status == http.StatusConflict && status.Code == "sandbox_not_ready"
}

func mapDetachedError(id, action string, err error) error {
	if err == nil {
		return nil
	}
	if isSandboxNotReady(err) {
		return fmt.Errorf("boat %s on %s: %w: %w", action, id, providers.ErrDetachedLost, err)
	}
	return mapSandboxNotFound(id, action, err)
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
