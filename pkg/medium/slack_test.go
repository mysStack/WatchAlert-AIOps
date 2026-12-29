package medium

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSlackMountedTarget(t *testing.T) {
	f := filepath.Join(t.TempDir(), "test")
	t.Setenv("WA_SLACK_WEBHOOK_FILE", f)
	t.Setenv("WA_SLACK_TENANT", "test")
	p := SendParams{Hook: SlackMountedHook, TenantId: "test"}
	if _, err := slackTarget(p); err == nil {
		t.Fatal("missing file accepted")
	}
	const sample = "https://hooks.slack.com/services/T123/B456/FAKE"
	for _, s := range []string{"http://hooks.slack.com/services/T123/B456/FAKE", sample + "?foo=secret", sample + "/extra", "https://hooks.slack.com.invalid/services/T123/B456/FAKE", sample} {
		if err := os.WriteFile(f, []byte(s+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		got, err := slackTarget(p)
		if (err == nil) != (s == sample) || err == nil && got != sample {
			t.Fatal("invalid URL handling")
		}
	}
	for _, tid := range []string{"", "other"} {
		p.TenantId = tid
		if _, err := slackTarget(p); err == nil {
			t.Fatal("wrong tenant accepted")
		}
	}
}
