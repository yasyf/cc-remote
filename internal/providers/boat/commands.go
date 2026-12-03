package boat

import (
	"bufio"
	"bytes"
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
	"unicode/utf8"

	"github.com/yasyf/cc-remote/internal/providers"
)

const (
	reconnectDelay     = 250 * time.Millisecond
	maxEmptyReconnects = 5
	maxStartingRetries = 12
)

const execWrapper = `import base64, os, selectors, subprocess, sys
b64in = sys.argv[1] == "1"
data = base64.b64decode(sys.stdin.buffer.read()) if b64in else b""
try:
    child = subprocess.Popen(sys.argv[2:], stdin=subprocess.PIPE if b64in else subprocess.DEVNULL, stdout=subprocess.PIPE, stderr=subprocess.PIPE)
except OSError as err:
    msg = base64.b64encode(("cc-remote: cannot start command: %s\n" % err).encode()) + b"\n"
    os.write(2, msg)
    sys.exit(127)
sel = selectors.DefaultSelector()
if b64in:
    os.set_blocking(child.stdin.fileno(), False)
    sel.register(child.stdin, selectors.EVENT_WRITE, 0)
sel.register(child.stdout, selectors.EVENT_READ, 1)
sel.register(child.stderr, selectors.EVENT_READ, 2)
pos = 0
def emit(fd, chunk):
    out = base64.b64encode(chunk) + b"\n"
    view = memoryview(out)
    while view:
        view = view[os.write(fd, view):]
while sel.get_map():
    for key, _ in sel.select():
        if key.data == 0:
            if pos < len(data):
                try:
                    pos += os.write(key.fd, memoryview(data)[pos:pos+65536])
                except BlockingIOError:
                    continue
                except BrokenPipeError:
                    pos = len(data)
            if pos >= len(data):
                sel.unregister(key.fileobj)
                child.stdin.close()
        else:
            chunk = os.read(key.fd, 65536)
            if chunk:
                emit(key.data, chunk)
            else:
                sel.unregister(key.fileobj)
code = child.wait()
sys.exit(code if code >= 0 else 128 - code)
`

type commandRequest struct {
	Command        string            `json:"command"`
	Cwd            string            `json:"cwd,omitempty"`
	Env            map[string]string `json:"env,omitempty"`
	Stdin          string            `json:"stdin,omitempty"`
	TimeoutSeconds int               `json:"timeoutSeconds,omitempty"`
	Stream         bool              `json:"stream,omitempty"`
	Detached       bool              `json:"detached,omitempty"`
}

type commandStreamFrame struct {
	Type      string `json:"type"`
	Data      string `json:"data"`
	ExitCode  *int   `json:"exitCode"`
	TimedOut  bool   `json:"timedOut"`
	Error     string `json:"error"`
	Message   string `json:"message"`
	Retryable bool   `json:"retryable"`
}

type commandStartedResponse struct {
	ProcessID int `json:"processId"`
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
	encodedIn := ""
	if stdin != nil {
		raw, err := io.ReadAll(stdin)
		if err != nil {
			return providers.Result{}, err
		}
		if len(raw) > 0 {
			hasIn = "1"
			encodedIn = base64.StdEncoding.EncodeToString(raw)
		}
	}
	argv := make([]string, 0, len(cmd)+5)
	argv = append(argv, "python3", "-I", "-S", "-c", execWrapper, hasIn)
	argv = append(argv, cmd...)
	var outBuf, errBuf bytes.Buffer
	code, err := p.streamCommand(ctx, id, commandRequest{
		Command: providers.ShellQuote(argv...),
		Stdin:   encodedIn,
		Stream:  true,
	}, &outBuf, &errBuf)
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
	req, err := plainCommandRequest(cmd, stdin)
	if err != nil {
		return providers.Result{}, err
	}
	req.Stream = true
	var errBuf bytes.Buffer
	code, err := p.streamCommand(ctx, id, req, stdout, &errBuf)
	if err != nil {
		return providers.Result{}, err
	}
	return providers.Result{Stderr: errBuf.Bytes(), ExitCode: code}, nil
}

func (p *Provider) Detach(ctx context.Context, id string, cmd []string, stdin io.Reader) (string, error) {
	req, err := plainCommandRequest(cmd, stdin)
	if err != nil {
		return "", err
	}
	req.Detached = true
	var started commandStartedResponse
	for attempt := 0; attempt <= maxStartingRetries; attempt++ {
		err = p.doJSON(ctx, http.MethodPost, "/sandboxes/"+url.PathEscape(id)+"/commands", nil, req, &started)
		if !isRetryableStart(err) || attempt == maxStartingRetries {
			break
		}
		if sleepErr := p.sleep(ctx, pollInterval); sleepErr != nil {
			return "", sleepErr
		}
	}
	if err != nil {
		return "", mapSandboxNotFound(id, "detach command", err)
	}
	if started.ProcessID <= 0 {
		return "", fmt.Errorf("boat sandbox %s detached command returned no processId", id)
	}
	return strconv.Itoa(started.ProcessID), nil
}

func (p *Provider) Attach(ctx context.Context, id, pid string, offset int, stdout io.Writer) (int, error) {
	if offset < 0 {
		return 0, fmt.Errorf("boat attach offset %d must be non-negative", offset)
	}
	stdoutOffset, stderrOffset := offset, 0
	emptyEOF := 0
	for {
		query := url.Values{
			"stdoutOffset": {strconv.Itoa(stdoutOffset)},
			"stderrOffset": {strconv.Itoa(stderrOffset)},
		}
		path := "/sandboxes/" + url.PathEscape(id) + "/commands/" + url.PathEscape(pid) + "/stream?" + query.Encode()
		resp, err := p.doStream(ctx, http.MethodGet, path, nil, nil)
		if err != nil {
			return 0, mapSandboxNotFound(id, "attach command "+pid, err)
		}
		code, done, progressed, streamErr := readAttachStream(resp.Body, &stdoutOffset, &stderrOffset, stdout)
		_ = resp.Body.Close()
		if done {
			return code, nil
		}
		if streamErr != nil {
			return 0, streamErr
		}
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		if progressed {
			emptyEOF = 0
		} else {
			emptyEOF++
			if emptyEOF > maxEmptyReconnects {
				return 0, fmt.Errorf("boat attach %s on %s ended without an exit frame", pid, id)
			}
			if err := p.sleep(ctx, reconnectDelay); err != nil {
				return 0, err
			}
		}
	}
}

func readAttachStream(body io.Reader, stdoutOffset, stderrOffset *int, stdout io.Writer) (int, bool, bool, error) {
	reader := bufio.NewReader(body)
	progressed := false
	for {
		line, readErr := reader.ReadBytes('\n')
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 {
			var frame commandAttachFrame
			if err := json.Unmarshal(trimmed, &frame); err != nil {
				if errors.Is(readErr, io.ErrUnexpectedEOF) {
					return 0, false, progressed, nil
				}
				return 0, false, progressed, fmt.Errorf("decode boat attach frame: %w", err)
			}
			switch frame.Type {
			case "attached", "heartbeat":
			case "stdout":
				progressed = true
				if stdout != nil && len(frame.Data) > 0 {
					if _, err := io.WriteString(stdout, frame.Data); err != nil {
						return 0, false, progressed, err
					}
				}
				if frame.NextOffset > *stdoutOffset {
					*stdoutOffset = frame.NextOffset
				} else {
					*stdoutOffset += len(frame.Data)
				}
			case "stderr":
				progressed = true
				if stdout != nil && len(frame.Data) > 0 {
					if _, err := io.WriteString(stdout, frame.Data); err != nil {
						return 0, false, progressed, err
					}
				}
				if frame.NextOffset > *stderrOffset {
					*stderrOffset = frame.NextOffset
				} else {
					*stderrOffset += len(frame.Data)
				}
			case "reconnect":
				*stdoutOffset = frame.StdoutOffset
				*stderrOffset = frame.StderrOffset
				return 0, false, true, nil
			case "exit":
				if frame.Status == "lost" {
					return 0, false, progressed, errors.New("boat detached command was lost")
				}
				if frame.ExitCode != nil {
					return *frame.ExitCode, true, progressed, nil
				}
				if frame.Signal != "" {
					return 128, true, progressed, nil
				}
				return 0, true, progressed, nil
			case "error":
				return 0, false, progressed, fmt.Errorf("boat attach error (%s): %s", frame.Error, frame.Message)
			}
		}
		if errors.Is(readErr, io.EOF) || errors.Is(readErr, io.ErrUnexpectedEOF) {
			return 0, false, progressed, nil
		}
		if readErr != nil {
			return 0, false, progressed, readErr
		}
	}
}

func (p *Provider) Kill(ctx context.Context, id, pid string) error {
	err := p.doJSON(ctx, http.MethodDelete, "/sandboxes/"+url.PathEscape(id)+"/commands/"+url.PathEscape(pid), nil, nil, nil)
	return mapSandboxNotFound(id, "kill command "+pid, err)
}

func (p *Provider) streamCommand(ctx context.Context, id string, req commandRequest, stdout, stderr io.Writer) (int, error) {
	path := "/sandboxes/" + url.PathEscape(id) + "/commands"
	for attempt := 0; attempt <= maxStartingRetries; attempt++ {
		resp, err := p.doStream(ctx, http.MethodPost, path, nil, req)
		if err != nil {
			if isRetryableStart(err) && attempt < maxStartingRetries {
				if sleepErr := p.sleep(ctx, pollInterval); sleepErr != nil {
					return 0, sleepErr
				}
				continue
			}
			return 0, mapSandboxNotFound(id, "command", err)
		}
		code, retryable, streamErr := readCommandStream(resp.Body, stdout, stderr)
		_ = resp.Body.Close()
		if streamErr == nil {
			return code, nil
		}
		if retryable && attempt < maxStartingRetries {
			if sleepErr := p.sleep(ctx, pollInterval); sleepErr != nil {
				return 0, sleepErr
			}
			continue
		}
		return 0, streamErr
	}
	return 0, fmt.Errorf("boat sandbox %s did not accept command after retries", id)
}

func readCommandStream(body io.Reader, stdout, stderr io.Writer) (int, bool, error) {
	reader := bufio.NewReader(body)
	for {
		line, readErr := reader.ReadBytes('\n')
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 {
			var frame commandStreamFrame
			if err := json.Unmarshal(trimmed, &frame); err != nil {
				return 0, false, fmt.Errorf("decode boat command frame: %w", err)
			}
			switch frame.Type {
			case "started":
			case "stdout":
				if stdout != nil && len(frame.Data) > 0 {
					if _, err := io.WriteString(stdout, frame.Data); err != nil {
						return 0, false, err
					}
				}
			case "stderr":
				if stderr != nil && len(frame.Data) > 0 {
					if _, err := io.WriteString(stderr, frame.Data); err != nil {
						return 0, false, err
					}
				}
			case "exit":
				if frame.TimedOut {
					return 0, false, errors.New("boat command timed out")
				}
				if frame.ExitCode != nil {
					return *frame.ExitCode, false, nil
				}
				return 0, false, nil
			case "error":
				return 0, frame.Retryable, fmt.Errorf("boat command error (%s): %s", frame.Error, frame.Message)
			}
		}
		if errors.Is(readErr, io.EOF) {
			return 0, false, errors.New("boat command stream ended without an exit frame")
		}
		if readErr != nil {
			return 0, false, readErr
		}
	}
}

func plainCommandRequest(cmd []string, stdin io.Reader) (commandRequest, error) {
	if len(cmd) == 0 {
		return commandRequest{}, errors.New("boat command requires argv")
	}
	command := providers.ShellQuote(cmd...)
	var inText string
	if stdin != nil {
		raw, err := io.ReadAll(stdin)
		if err != nil {
			return commandRequest{}, err
		}
		if len(raw) > 0 {
			if utf8.Valid(raw) && !bytes.ContainsRune(raw, 0) {
				inText = string(raw)
			} else {
				inText = base64.StdEncoding.EncodeToString(raw)
				command = "base64 -d | " + command
			}
		}
	}
	return commandRequest{Command: command, Stdin: inText}, nil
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
