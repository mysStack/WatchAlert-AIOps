//go:build resultcontract

package consumer

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
	"watchAlert/internal/models"
)

// Started only inside the disposable, offline network created by the contract test.
func TestResultContract(t *testing.T) {
	if os.Getenv("WA_RESULT_CONTRACT") != "isolated" {
		t.Skip()
	}
	c, store, rc, r := resultFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s, err := c.delivery.StartResults(ctx, c.prepareResult)
	if err != nil || s == nil {
		t.Fatal("start", err)
	}
	c.results = s
	if _, err := c.delivery.Record(ctx, &rc.e, nil); err != nil {
		t.Fatal(err)
	}
	if err = store.db.Table("console_outbox").Where("state = ?", "pending").Update("state", "delivered").Error; err != nil {
		t.Fatal(err)
	}
	if !c.waitForResult(store.centers.fc, &rc.e) {
		t.Fatal("ordinary not deferred")
	}
	extra := store.centers.fc
	extra.NoticeIds = []string{"n", "other"}
	if c.waitForResult(extra, &rc.e) {
		t.Fatal("other route deferred")
	}
	var critical models.AlertCurEvent = rc.e
	critical.Severity = "P1"
	if c.waitForResult(store.centers.fc, &critical) {
		t.Fatal("severe deferred")
	}
	b, _ := json.Marshal(r)
	if err = os.WriteFile("/tmp/input.json", b, 0600); err != nil {
		t.Fatal(err)
	}
	select {
	case rec := <-store.notices.records:
		if rec.Status != 0 || rec.NType != "Slack" || rec.NObj != "n" || rec.EventId != "event" || !strings.Contains(rec.AlarmMsg, "case01") {
			t.Fatal("wrong notification record")
		}
	case <-time.After(40 * time.Second):
		t.Fatal("missing notification record")
	}
	for i := 0; i < 150; i++ {
		if _, err := os.Stat("/tmp/finished"); err == nil {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if _, err := os.Stat("/tmp/finished"); err != nil {
		t.Fatal("no client confirmation")
	}
	if len(store.notices.records) != 0 {
		t.Fatal("duplicate notification")
	}
	var count int64
	if err = store.db.Table("console_result_receipts").Where("state = ?", "sent").Count(&count).Error; err != nil || count != 1 {
		t.Fatal("missing receipt")
	}
}
