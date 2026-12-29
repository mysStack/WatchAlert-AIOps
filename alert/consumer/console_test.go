package consumer

import (
	"context"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
	"watchAlert/alert/console"
	"watchAlert/alert/mute"
	"watchAlert/internal/cache"
	"watchAlert/internal/ctx"
	"watchAlert/internal/models"
)

type consoleCache struct {
	cache.InterEntryCache
	cache.AlertCacheInterface
	cache.SilenceCacheInterface
	removed int
}

func (c *consoleCache) Alert() cache.AlertCacheInterface       { return c }
func (c *consoleCache) Silence() cache.SilenceCacheInterface   { return c }
func (c *consoleCache) GetAlertMutes(string) ([]string, error) { return []string{"mute"}, nil }
func (c *consoleCache) WithIdGetMuteFromCache(string, string) (*models.AlertSilences, error) {
	return &models.AlertSilences{Status: 1, Labels: []models.SilenceLabel{{Key: "pod", Operator: "=", Value: "silenced"}}}, nil
}
func (c *consoleCache) RemoveRecoveredEvent(*models.AlertCurEvent) error { c.removed++; return nil }

func TestConsoleBeforeGrouping(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	defer sqlDB.Close()
	server := httptest.NewTLSServer(http.NotFoundHandler())
	defer server.Close()
	dir := t.TempDir()
	ca := filepath.Join(dir, "ca")
	token := filepath.Join(dir, "token")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(token, []byte("test-token-012345678901234567890123456789"), 0600); err != nil {
		t.Fatal(err)
	}
	for k, v := range map[string]string{"ENABLED": "true", "TENANT": "test", "CENTER": "fc", "RULES": "r", "TOKEN_FILE": token, "CA_FILE": ca} {
		t.Setenv("WA_CONSOLE_"+k, v)
	}
	d, err := console.Open(db)
	if err != nil {
		t.Fatal(err)
	}
	old := ctx.Redis
	rc := &consoleCache{}
	ctx.Redis = rc
	mute.InvalidateSilenceCache("test")
	defer func() { ctx.Redis = old; mute.InvalidateSilenceCache("test") }()
	c := &Consume{ctx: &ctx.Context{Ctx: context.Background(), Redis: rc}, delivery: d}
	yes := true
	fc := models.FaultCenter{ID: "fc", TenantId: "test", RecoverNotify: &yes, AggregationType: "Rule"}
	events := map[string]*models.AlertCurEvent{}
	for _, id := range []string{"pod-a", "pod-b", "silenced", "suppressed"} {
		e := &models.AlertCurEvent{TenantId: "test", RuleId: "r", FaultCenterId: "fc", EventId: id, Severity: "P2", Status: models.StateAlerting, Fingerprint: id, FirstTriggerTime: 1700000000, LastEvalTime: 1700000010, Labels: map[string]any{"pod": id}}
		if id == "suppressed" {
			e.Status = models.StateSuppression
		}
		events[id] = e
	}
	count := func(expected int64) {
		t.Helper()
		var n int64
		if err := db.Table("console_outbox").Count(&n).Error; err != nil || n != expected {
			t.Fatalf("rows=%d expected=%d %v", n, expected, err)
		}
	}
	// No NoticeIds configured. Both eligible events must reach the machine queue.
	c.filterAlertEvents(fc, events)
	c.filterAlertEvents(fc, events)
	count(2)
	e := events["pod-a"]
	if e.LastSendTime != 0 {
		t.Fatal("changed human notification state")
	}
	e.Status = models.StateRecovered
	e.IsRecovered = true
	e.RecoverTime = e.LastEvalTime
	c.filterAlertEvents(fc, events)
	count(2)
	if rc.removed != 0 {
		t.Fatal("deleted cache after database failure")
	}
	if err := db.AutoMigrate(&models.AlertHisEvent{}); err != nil {
		t.Fatal(err)
	}
	c.filterAlertEvents(fc, events)
	count(3)
	if rc.removed != 1 {
		t.Fatal("recovery not removed after commit")
	}
}
