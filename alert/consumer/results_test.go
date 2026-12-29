package consumer

import (
	"context"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/go-redis/redis"
	"gorm.io/gorm"
	"watchAlert/alert/console"
	"watchAlert/alert/mute"
	"watchAlert/alert/process"
	"watchAlert/internal/cache"
	"watchAlert/internal/ctx"
	"watchAlert/internal/models"
	"watchAlert/internal/repo"
	"watchAlert/pkg/medium"
)

type resultStore struct {
	repo.InterEntryRepo
	db      *gorm.DB
	notices resultNotices
	centers resultCenters
}

func (s *resultStore) DB() *gorm.DB                           { return s.db }
func (s *resultStore) Notice() repo.InterNoticeRepo           { return &s.notices }
func (s *resultStore) FaultCenter() repo.InterFaultCenterRepo { return &s.centers }

type resultCenters struct {
	repo.InterFaultCenterRepo
	fc models.FaultCenter
}

func (c *resultCenters) Get(string, string, string) (models.FaultCenter, error) { return c.fc, nil }

type resultNotices struct {
	repo.InterNoticeRepo
	notice  models.AlertNotice
	records chan models.NoticeRecord
}

func (n *resultNotices) Get(string, string) (models.AlertNotice, error) { return n.notice, nil }
func (n *resultNotices) AddRecord(r models.NoticeRecord) error          { n.records <- r; return nil }

type resultCache struct {
	consoleCache
	e       models.AlertCurEvent
	missing bool
}

func (r *resultCache) Alert() cache.AlertCacheInterface { return r }
func (r *resultCache) GetEventFromCache(string, string, string) (models.AlertCurEvent, error) {
	if r.missing {
		return models.AlertCurEvent{}, redis.Nil
	}
	return r.e, nil
}
func resultFixture(t *testing.T) (*Consume, *resultStore, *resultCache, console.Result) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	sql, _ := db.DB()
	sql.SetMaxOpenConns(1)
	t.Cleanup(func() { sql.Close() })
	if err = db.AutoMigrate(&models.AlertHisEvent{}); err != nil {
		t.Fatal(err)
	}
	store := &resultStore{db: db}
	yes := true
	store.centers.fc = models.FaultCenter{TenantId: "test", ID: "fc", RecoverNotify: &yes, NoticeIds: []string{"n"}}
	store.notices.notice = models.AlertNotice{Uuid: "n", TenantId: "test", Name: "pilot", Routes: []models.Route{{NoticeType: "Slack", Hook: medium.SlackMountedHook, Severitys: []string{"P2", "P1"}}}}
	store.notices.records = make(chan models.NoticeRecord, 3)
	rc := &resultCache{e: models.AlertCurEvent{TenantId: "test", FaultCenterId: "fc", RuleId: "r", EventId: "event", Fingerprint: "fp", RuleName: "demo", FirstTriggerTime: time.Now().Unix() - 120, LastEvalTime: time.Now().Unix(), Status: models.StateAlerting, Severity: "P2", Labels: map[string]any{"pod": "test"}}}
	old := ctx.Redis
	ctx.Redis = rc
	mute.InvalidateSilenceCache("test")
	t.Cleanup(func() { ctx.Redis = old; mute.InvalidateSilenceCache("test") })
	ca := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(ca.Close)
	dir := t.TempDir()
	if err = os.WriteFile(filepath.Join(dir, "ca"), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(dir, "token"), []byte(strings.Repeat("f", 48)), 0600); err != nil {
		t.Fatal(err)
	}
	for k, v := range map[string]string{"ENABLED": "true", "TENANT": "test", "CENTER": "fc", "RULES": "r", "CA_FILE": filepath.Join(dir, "ca"), "TOKEN_FILE": filepath.Join(dir, "token")} {
		t.Setenv("WA_CONSOLE_"+k, v)
	}
	d, err := console.Open(db)
	if err != nil {
		t.Fatal(err)
	}
	c := &Consume{delivery: d, ctx: &ctx.Context{DB: store, Redis: rc, Ctx: context.Background()}}
	r := console.Result{Tenant: "test", Rule: "r", Event: "event", Fingerprint: "fp", Started: rc.e.FirstTriggerTime, Outcome: "approval_required", Summary: "disk 92%", Recommendation: "expand 100 GiB", Evidence: "case01"}
	return c, store, rc, r
}
func TestResultPolicy(t *testing.T) {
	c, store, rc, r := resultFixture(t)
	check := func(want int) {
		t.Helper()
		send, got := c.prepareResult(r, "fc", "n")
		if got != want || (send != nil) != (want == 200) {
			t.Fatalf("got %d want %d", got, want)
		}
	}
	check(200)
	if !strings.Contains(resultContent(rc.e, r), "等待人工审批") {
		t.Fatal("missing approval message")
	}
	rc.e.Labels["pod"] = "silenced"
	check(403)
	rc.e.Labels["pod"] = "test"
	rc.e.Status = models.StateSuppression
	check(409)
	rc.e.Status = models.StatePendingRecovery
	check(409)
	rc.e.Status = models.StateAlerting
	rc.e.FirstTriggerTime++
	check(409)
	rc.e.FirstTriggerTime--
	store.centers.fc.NoticeIds = nil
	check(403)
	store.centers.fc.NoticeIds = []string{"n"}
	store.notices.notice.Routes[0].Severitys = []string{"P1"}
	check(403)
	store.notices.notice.Routes[0].Severitys = []string{"P2"}
	store.notices.notice.Routes[0].Hook = "https://example.invalid"
	check(403)
	store.notices.notice.Routes[0].Hook = medium.SlackMountedHook
	rc.missing = true
	check(409)
	r.Outcome = "verified_recovery"
	check(409)
	h := process.HistoryEvent(rc.e)
	h.RecoverTime = time.Now().Unix()
	if err := store.db.Create(&h).Error; err != nil {
		t.Fatal(err)
	}
	check(200)
	rc.missing = false
	rc.e.EventId = "new"
	check(409)
}
