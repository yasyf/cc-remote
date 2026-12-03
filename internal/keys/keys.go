package keys

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/yasyf/cc-remote/internal/awskey"
	"github.com/yasyf/cc-remote/internal/state"
)

const (
	Timeout     = 30 * time.Second
	RenewBefore = time.Hour
)

func Output(ctx context.Context, dir state.Dir, command []string) ([]byte, error) {
	if native, ok := awskey.Parse(command); ok {
		return awskey.NewStore(dir.AWSSessions(), RenewBefore).Output(ctx, native)
	}
	return exec.CommandContext(ctx, command[0], command[1:]...).Output()
}

func Capture(ctx context.Context, dir state.Dir, command []string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, Timeout)
	defer cancel()
	out, err := Output(ctx, dir, command)
	if err != nil {
		clear(out)
		return nil, fmt.Errorf("key command %s: %w", strings.Join(command, " "), err)
	}
	key := bytes.TrimSpace(out)
	if len(key) == 0 || bytes.ContainsAny(key, "\r\n") {
		clear(out)
		return nil, fmt.Errorf("key command %s must print exactly one non-empty line", strings.Join(command, " "))
	}
	return key, nil
}
