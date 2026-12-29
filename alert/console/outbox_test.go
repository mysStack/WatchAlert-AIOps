package console

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"watchAlert/alert/process"
	"watchAlert/internal/models"

	"github.com/glebarez/sqlite"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

const testToken = "test-token-012345678901234567890123456789"

func testConfig(t *testing.T, handler http.HandlerFunc) (*gorm.DB, *httptest.Server) {
	t.Helper()
	tmp := t.TempDir()
	server := httptest.NewTLSServer(handler)
	t.Cleanup(server.Close)
	token := filepath.Join(tmp, "credential")
	ca := filepath.Join(tmp, "ca.pem")
	if err := os.WriteFile(token, []byte(testToken), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	for k, v := range map[string]string{"ENABLED": "true", "TENANT": "tenant", "CENTER": "fc", "RULES": "r", "TOKEN_FILE": token, "CA_FILE": ca} {
		t.Setenv("WA_CONSOLE_"+k, v)
	}
	var driver gorm.Dialector = sqlite.Open(filepath.Join(tmp, "test.db"))
	if dir := os.Getenv("WA_ISOLATED_TEST_DIR"); dir != "" && (t.Name() == "TestTransactionPerEventRetryAndRecovery" || t.Name() == "TestResultLifecycle") {
		database := "wa_isolated_test"
		if t.Name() == "TestResultLifecycle" {
			database = "wa_result_test"
		}
		driver = mysql.Open("root@unix(" + filepath.Join(dir, "mysql.sock") + ")/" + database + "?parseTime=true")
	}
	db, err := gorm.Open(driver, &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sqlDB.Close() })
	return db, server
}
func localClient(t *testing.T, db *gorm.DB, s *httptest.Server) *Delivery {
	t.Helper()
	d, err := Open(db)
	if err != nil || d == nil {
		t.Fatalf("open: %v", err)
	}
	tr := d.client.Transport.(*http.Transport)
	tr.TLSClientConfig.ServerName = "127.0.0.1"
	tr.DialContext = func(ctx context.Context, n, addr string) (net.Conn, error) {
		if addr != "holmes-console-receiver.holmesgpt.svc:9443" {
			return nil, fmt.Errorf("unexpected destination")
		}
		return (&net.Dialer{}).DialContext(ctx, n, s.Listener.Addr().String())
	}
	t.Cleanup(d.client.CloseIdleConnections)
	return d
}
func event(id string) models.AlertCurEvent {
	return models.AlertCurEvent{TenantId: "tenant", FaultCenterId: "fc", RuleId: "r", EventId: id, FirstTriggerTime: 1780000000,
		LastEvalTime: 1780000060, Severity: "P2", Fingerprint: "fp-" + id, Status: models.StateAlerting,
		Labels: map[string]any{"pod": "pod-" + id, "user": "DROP_ME", "node": 123}, Annotations: "DROP_ME", SearchQL: "DROP_ME", DutyUser: "DROP_ME"}
}
func TestOffAndScope(t *testing.T) {
	t.Setenv("WA_CONSOLE_ENABLED", "")
	if d, err := Open(nil); d != nil || err != nil {
		t.Fatal("expected off")
	}
	db, s := testConfig(t, func(w http.ResponseWriter, r *http.Request) { t.Error("unexpected send") })
	d := localClient(t, db, s)
	yes := true
	fc := models.FaultCenter{TenantId: "tenant", ID: "fc", RecoverNotify: &yes}
	e := event("a")
	if !d.Accepts(fc, &e) {
		t.Fatal("wrong scope")
	}
	for _, other := range []models.FaultCenter{{TenantId: "other", ID: "fc", RecoverNotify: &yes}, {TenantId: "tenant", ID: "fc"}, {TenantId: "tenant", ID: "other", RecoverNotify: &yes}} {
		if d.Accepts(other, &e) {
			t.Fatal("cross-scope")
		}
	}
	e.RuleId = "not-approved"
	if d.Accepts(fc, &e) {
		t.Fatal("rule scope")
	}
	t.Setenv("WA_CONSOLE_RULES", "*")
	if _, err := Open(db); err == nil {
		t.Fatal("wildcard accepted")
	}
}

func TestTransactionPerEventRetryAndRecovery(t *testing.T) {
	var received atomic.Int32
	db, s := testConfig(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.Header.Get("Authorization") != "Bearer "+testToken || r.URL.Path != "/integrations/watchalert/events" || r.Method != "POST" {
			t.Error("bad request")
		}
		if strings.Contains(string(body), "DROP_ME") || strings.Contains(string(body), testToken) || !strings.Contains(string(body), `"pod":"pod-`) {
			t.Error("wrong fields")
		}
		if received.Add(1) == 3 {
			http.Error(w, "DROP_ME", 503)
			return
		}
		w.WriteHeader(200)
	})
	d := localClient(t, db, s)
	ctx := context.Background()
	now := time.Now().Unix()
	for _, id := range []string{"a", "b"} {
		e := event(id)
		for _, first := range []bool{true, false} {
			fresh, err := d.Record(ctx, &e, nil)
			if err != nil || fresh != first {
				t.Fatalf("dedup: %v %v", fresh, err)
			}
		}
		if sent, err := d.step(ctx, now); !sent || err != nil {
			t.Fatal(err)
		}
	}
	e := event("a")
	e.Status = models.StateRecovered
	e.IsRecovered = true
	e.RecoverTime = e.LastEvalTime
	h := process.HistoryEvent(e)
	// Missing history table must roll back the recovery outbox row.
	if _, err := d.Record(ctx, &e, &h); err == nil {
		t.Fatal("missing archive error")
	}
	var count int64
	db.Model(&message{}).Count(&count)
	if count != 2 {
		t.Fatal("orphaned recovery")
	}
	if err := db.AutoMigrate(&models.AlertHisEvent{}); err != nil {
		t.Fatal(err)
	}
	for _, first := range []bool{true, false} {
		fresh, err := d.Record(ctx, &e, &h)
		if err != nil || fresh != first {
			t.Fatalf("archive: %v %v", fresh, err)
		}
	}
	db.Model(&models.AlertHisEvent{}).Count(&count)
	if count != 1 {
		t.Fatal("history duplicate")
	}
	if _, err := d.step(ctx, now); err != nil {
		t.Fatal(err)
	}
	if sent, err := d.step(ctx, now); err != nil || sent {
		t.Fatal("retry must wait")
	}
	// Simulate an independent worker starting after the 503.
	next := localClient(t, db, s)
	if sent, err := next.step(ctx, now+60); err != nil || !sent {
		t.Fatal("failed replay")
	}
	if sent, err := next.step(ctx, now+90); err != nil || sent {
		t.Fatal("success redelivered")
	}
	db.Model(&message{}).Where("state = ? AND payload IS NULL", "delivered").Count(&count)
	if count != 3 || received.Load() != 4 {
		t.Fatalf("delivered=%d requests=%d", count, received.Load())
	}
}
func TestRejectIdentityRedirectAndOtherSuccessCodes(t *testing.T) {
	var calls atomic.Int32
	db, s := testConfig(t, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			http.Redirect(w, r, "/do-not-follow", 302)
			return
		}
		w.WriteHeader(204)
	})
	for _, mode := range []string{"name", "ca", "redirect", "204"} {
		d := localClient(t, db, s)
		cfg := d.client.Transport.(*http.Transport).TLSClientConfig
		switch mode {
		case "name":
			cfg.ServerName = "mismatch.invalid"
		case "ca":
			cfg.RootCAs = x509.NewCertPool()
		}
		code, retry := d.send(context.Background(), []byte("{}"))
		if retry || code == "ok" || ((mode == "ca" || mode == "name") && code != "tls_identity") {
			t.Errorf("%s result %q retry %t", mode, code, retry)
		}
	}
	if calls.Load() != 2 {
		t.Fatalf("untrusted destination or redirect, requests %d", calls.Load())
	}
}

func TestRetryExhaustionAndLease(t *testing.T) {
	var calls atomic.Int32
	db, s := testConfig(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Error(w, "DROP_ME", 503)
	})
	d := localClient(t, db, s)
	ctx := context.Background()
	e := event("retry")
	if _, err := d.Record(ctx, &e, nil); err != nil {
		t.Fatal(err)
	}
	var m message
	db.First(&m)
	now := time.Now().Unix()
	db.Model(&m).Updates(map[string]any{"due": now + 30, "attempts": 1})
	if ok, err := d.step(ctx, now); err != nil || ok {
		t.Fatal("active lease stolen")
	}
	for i := 1; i < maxAttempts; i++ {
		if ok, err := d.step(ctx, now+600); !ok || err != nil {
			t.Fatal("retry missing")
		}
	}
	if ok, err := d.step(ctx, now+3600); ok || err != nil {
		t.Fatal("retried terminal message")
	}
	db.First(&m)
	if m.State != "failed" || m.Result != "http_503" || m.Attempts != maxAttempts || calls.Load() != maxAttempts-1 {
		t.Fatal("retry limit")
	}
}
