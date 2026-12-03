package boat

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
)

const maxEmptyReconnects = 5

type PromptRequest struct {
	Prompt          string `json:"prompt"`
	Provider        string `json:"provider,omitempty"`
	Model           string `json:"model,omitempty"`
	ReasoningEffort string `json:"reasoningEffort,omitempty"`
	New             bool   `json:"new,omitempty"`
	ConversationID  string `json:"conversationId,omitempty"`
}

type PromptResponse struct {
	PromptID       string `json:"promptId"`
	ConversationID string `json:"conversationId"`
}

type PromptRun struct {
	ID             string `json:"id"`
	PromptID       string `json:"promptId"`
	SandboxID      string `json:"sandboxId"`
	Status         string `json:"status"`
	Done           bool   `json:"done"`
	ConversationID string `json:"conversationId,omitempty"`
}

type PromptEvent struct {
	ID             string          `json:"id,omitempty"`
	Type           string          `json:"type"`
	ConversationID string          `json:"conversationId,omitempty"`
	Data           PromptEventData `json:"data"`
}

type PromptEventData struct {
	Content string `json:"content,omitempty"`
	Error   string `json:"error,omitempty"`
}

type PromptFrame struct {
	Type               string          `json:"type"`
	ConversationID     string          `json:"conversationId,omitempty"`
	PromptID           string          `json:"promptId,omitempty"`
	MessageID          string          `json:"messageId,omitempty"`
	Offset             int             `json:"offset,omitempty"`
	Text               string          `json:"text,omitempty"`
	Event              *PromptEvent    `json:"event,omitempty"`
	StreamedMessageIDs []string        `json:"streamedMessageIds,omitempty"`
	PromptRun          *PromptRun      `json:"promptRun,omitempty"`
	Cursor             string          `json:"cursor,omitempty"`
	Error              string          `json:"error,omitempty"`
	Message            string          `json:"message,omitempty"`
	Raw                json.RawMessage `json:"-"`
}

func (p *Provider) Prompt(ctx context.Context, id string, req PromptRequest) (PromptResponse, error) {
	var out PromptResponse
	err := p.doJSON(ctx, http.MethodPost, "/sandboxes/"+url.PathEscape(id)+"/prompt", nil, req, &out)
	var status *StatusError
	if errors.As(err, &status) && status.Status == http.StatusConflict && status.Code == "provider_not_configured" {
		return PromptResponse{}, fmt.Errorf("boat sandbox %s has no credentials for agent provider %q (%s); configure ANTHROPIC_API_KEY, CLAUDE_CODE_OAUTH_TOKEN, or OPENAI_API_KEY in the sandbox env at create", id, req.Provider, status.Message)
	}
	if err != nil {
		return PromptResponse{}, mapSandboxNotFound(id, "prompt", err)
	}
	if out.PromptID == "" {
		return PromptResponse{}, fmt.Errorf("boat prompt on %s returned no promptId", id)
	}
	return out, nil
}

func (p *Provider) StreamPrompt(ctx context.Context, id, promptID string, onFrame func(PromptFrame) error) error {
	cursor := ""
	emptyEOF := 0
	for {
		query := url.Values{"promptId": {promptID}}
		if cursor != "" {
			query.Set("cursor", cursor)
		}
		path := "/sandboxes/" + url.PathEscape(id) + "/events/stream?" + query.Encode()
		resp, err := p.doStream(ctx, http.MethodGet, path, nil, nil)
		if err != nil {
			return mapSandboxNotFound(id, "events stream", err)
		}
		done, progressed, streamErr := readPromptStream(resp.Body, promptID, &cursor, onFrame)
		_ = resp.Body.Close()
		if done {
			return streamErr
		}
		if streamErr != nil {
			return streamErr
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if progressed {
			emptyEOF = 0
		} else {
			emptyEOF++
			if emptyEOF > maxEmptyReconnects {
				return fmt.Errorf("boat prompt stream %s on %s ended without a done frame", promptID, id)
			}
			if err := p.sleep(ctx, reconnectDelay); err != nil {
				return err
			}
		}
	}
}

func readPromptStream(body io.Reader, promptID string, cursor *string, onFrame func(PromptFrame) error) (bool, bool, error) {
	reader := bufio.NewReader(body)
	progressed := false
	for {
		line, readErr := reader.ReadBytes('\n')
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 {
			var frame PromptFrame
			if err := json.Unmarshal(trimmed, &frame); err != nil {
				if readErr != nil {
					return false, progressed, nil
				}
				return false, progressed, fmt.Errorf("decode boat prompt frame: %w", err)
			}
			frame.Raw = bytes.Clone(trimmed)
			if frame.Cursor != "" {
				*cursor = frame.Cursor
			}
			switch frame.Type {
			case "reconnect":
				return false, true, nil
			case "done":
				if err := onFrame(frame); err != nil {
					return true, true, err
				}
				if frame.PromptRun != nil && (frame.PromptRun.Status == "failed" || frame.PromptRun.Status == "interrupted") {
					return true, true, fmt.Errorf("boat prompt %s ended with status %s", promptID, frame.PromptRun.Status)
				}
				return true, true, nil
			case "error":
				return true, progressed, fmt.Errorf("boat prompt stream error (%s): %s", frame.Error, frame.Message)
			default:
				progressed = true
				if err := onFrame(frame); err != nil {
					return true, progressed, err
				}
			}
		}
		if errors.Is(readErr, io.EOF) || errors.Is(readErr, io.ErrUnexpectedEOF) {
			return false, progressed, nil
		}
		if readErr != nil {
			return false, progressed, readErr
		}
	}
}
