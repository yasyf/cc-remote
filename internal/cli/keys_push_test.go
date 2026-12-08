package cli

import (
	"reflect"
	"testing"

	"github.com/yasyf/cc-remote/internal/frontends/orca"
	"github.com/yasyf/cc-remote/internal/state"
)

func TestOnlyKeysPicksTheNamedKeysAndRefusesOneTheConfigLacks(t *testing.T) {
	keys := map[string][]string{"github": {"gh", "auth", "token"}, "aws": {"aws"}, "anthropic": {"security"}}
	got, err := onlyKeys(keys, []string{"github", "aws"})
	if err != nil || !reflect.DeepEqual(got, map[string][]string{"github": keys["github"], "aws": keys["aws"]}) {
		t.Fatalf("onlyKeys(github,aws) = %v, %v; want just github and aws", got, err)
	}
	if got, _ := onlyKeys(keys, nil); !reflect.DeepEqual(got, keys) {
		t.Fatalf("onlyKeys(nil) = %v; want every key", got)
	}
	if _, err := onlyKeys(keys, []string{"trunk"}); err == nil {
		t.Fatal("onlyKeys(trunk) succeeded; want a refusal naming the missing key")
	}
}

func TestCaptureKeysWithoutTheAgentKeyCapturesTheRest(t *testing.T) {
	got, err := captureKeys(t.Context(), state.Dir(t.TempDir()), map[string][]string{"github": {"echo", "gh-sentinel"}}, orca.Agent{Kind: orca.AgentClaude})
	if err != nil || got.key != nil || string(got.github) != "gh-sentinel" {
		t.Fatalf("captureKeys(github only) = %q, %q, %v; want no model key and the GitHub token", got.key, got.github, err)
	}
}
