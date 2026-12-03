package cli

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/spf13/cobra"

	"github.com/yasyf/cc-remote/internal/providers"
	"github.com/yasyf/cc-remote/internal/providers/boat"
	"github.com/yasyf/cc-remote/internal/remote"
)

func newPromptCmd() *cobra.Command {
	var flags selection
	var agent, model, effort, resume string
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "prompt <machine> [--agent claude|codex] [--model <model>] [--effort <effort>] [--resume <conversation>] -- <prompt>",
		Short: "Send a prompt to a Boat sandbox's native agent server and stream the reply",
		Long: `prompt queues a natural-language prompt on a Boat sandbox via POST /sandboxes/{id}/prompt
and follows GET /sandboxes/{id}/events/stream until done, printing text deltas to stdout.
Pass --json to print each raw NDJSON stream frame. A dropped stream resumes automatically
from the last cursor. Refused on providers other than boat.`,
		Args: cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			text := strings.Join(args[1:], " ")
			if strings.TrimSpace(text) == "" {
				return fmt.Errorf("prompt text must not be empty")
			}
			cfg, err := flags.load()
			if err != nil {
				return err
			}
			kind := cmp.Or(flags.provider, cfg.Provider)
			if kind != boat.Name {
				return fmt.Errorf("prompt is only supported on the %s provider, not %s", boat.Name, kind)
			}
			provider, err := openProvider(cfg, kind)
			if err != nil {
				return err
			}
			req := boat.PromptRequest{
				Prompt:          text,
				Provider:        agent,
				Model:           model,
				ReasoningEffort: effort,
				New:             resume == "",
				ConversationID:  resume,
			}
			return runPrompt(cmd.Context(), provider, args[0], req, asJSON, cmd.OutOrStdout(), cmd.ErrOrStderr())
		},
	}
	cmd.Flags().StringVar(&agent, "agent", "", "agent harness to run: claude, codex, or another boat harness")
	cmd.Flags().StringVar(&model, "model", "", "model id for the agent harness")
	cmd.Flags().StringVar(&effort, "effort", "", "reasoning effort level for the model")
	cmd.Flags().StringVar(&resume, "resume", "", "conversation id to continue instead of starting a new conversation")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print the raw NDJSON event stream frames")
	flags.bind(cmd)
	return cmd
}

func runPrompt(ctx context.Context, provider providers.Provider, machine string, req boat.PromptRequest, asJSON bool, out, notes io.Writer) error {
	boatProvider, ok := provider.(*boat.Provider)
	if !ok {
		return fmt.Errorf("prompt is only supported on the %s provider", boat.Name)
	}
	resp, err := boatProvider.Prompt(ctx, machine, req)
	if err != nil {
		return err
	}
	if !asJSON && resp.ConversationID != "" {
		if _, err := fmt.Fprintf(notes, "%s: conversation %s (prompt %s)\n", remote.Prefix, resp.ConversationID, resp.PromptID); err != nil {
			return err
		}
	}
	var wrote bool
	var lastByte byte
	err = boatProvider.StreamPrompt(ctx, machine, resp.PromptID, func(frame boat.PromptFrame) error {
		if asJSON {
			if _, err := out.Write(frame.Raw); err != nil {
				return err
			}
			_, err := out.Write([]byte("\n"))
			return err
		}
		if frame.Type == "text_delta" && frame.Text != "" {
			if _, err := io.WriteString(out, frame.Text); err != nil {
				return err
			}
			wrote = true
			lastByte = frame.Text[len(frame.Text)-1]
		}
		return nil
	})
	if err != nil {
		return err
	}
	if !asJSON && wrote && lastByte != '\n' {
		_, err = io.WriteString(out, "\n")
	}
	return err
}
