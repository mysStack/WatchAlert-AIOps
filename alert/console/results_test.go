package console

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestResultLifecycle(t *testing.T) {
	db, s := testConfig(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) })
	d := localClient(t, db, s)
	sql, _ := db.DB()
	sql.SetMaxOpenConns(1)
	if err := db.AutoMigrate(&receipt{}); err != nil {
		t.Fatal(err)
	}
	e := event("pilot")
	r := Result{Tenant: e.TenantId, Rule: e.RuleId, Event: e.EventId, Started: e.FirstTriggerTime, Fingerprint: e.Fingerprint, Outcome: "approval_required", Summary: "磁盘使用率 92%", Recommendation: "申请扩容 100 GiB", Evidence: "case01"}
	var sent atomic.Int32
	srv := &Results{d: d, Notice: "notice", DeferP2: true, token: testToken, prepare: func(r Result, center, notice string) (func() error, int) {
		if center != "fc" || notice != "notice" {
			return nil, 403
		}
		return func() error {
			sent.Add(1)
			if r.Recovery() {
				return errors.New("unknown")
			}
			return nil
		}, 200
	}}
	ctx := context.Background()
	expect := func(r Result, want int) {
		t.Helper()
		if status := srv.accept(ctx, r); status != want {
			t.Fatalf("got %d want %d", status, want)
		}
	}
	expect(r, 409)
	if _, err := d.Record(ctx, &e, nil); err != nil {
		t.Fatal(err)
	}
	expect(r, 503)
	if !srv.Wait(&e, 30, time.Now()) || srv.Wait(&e, 30, time.Now().Add(6*time.Minute)) {
		t.Fatal("P2 fallback failed")
	}
	for _, critical := range []string{"P0", "P1", "unknown"} {
		other := e
		other.Severity = critical
		if srv.Wait(&other, 30, time.Now()) {
			t.Fatal("critical notification suppressed")
		}
	}
	if ok, err := d.step(ctx, time.Now().Unix()); !ok || err != nil {
		t.Fatal("forward failed", err)
	}
	bad := r
	bad.Tenant = "other"
	expect(bad, 403)
	bad = r
	bad.Started++
	expect(bad, 409)
	bad = r
	bad.Summary = "<!channel>"
	expect(bad, 422)
	bad = r
	bad.Outcome = "execute"
	expect(bad, 422)
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if status := srv.accept(ctx, r); status != 200 && status != 503 {
				t.Errorf("concurrent status %d", status)
			}
		}()
	}
	wg.Wait()
	expect(r, 200)
	if sent.Load() != 1 || !srv.Wait(&e, 30, time.Now().Add(time.Minute)) || srv.Wait(&e, 30, time.Now().Add(31*time.Minute)) {
		t.Fatal("receipt or repeat interval")
	}
	bad = r
	bad.Summary = "changed"
	expect(bad, 409)
	r.Outcome = "verified_recovery"
	expect(r, 502)
	expect(r, 409)
	if sent.Load() != 2 {
		t.Fatal("ambiguous response retried")
	}
	payload, _ := json.Marshal(r)
	for _, c := range []struct {
		body, auth string
		verified   bool
		want       int
	}{
		{string(payload), testToken, false, 403}, {string(payload), "wrong", true, 401},
		{strings.Repeat("x", 8193), testToken, true, 413}, {`{"hook":"untrusted"}`, testToken, true, 400},
		{string(payload) + "{}", testToken, true, 400}, {string(payload), testToken, true, 409},
	} {
		req := httptest.NewRequest("POST", "/integrations/console/results", strings.NewReader(c.body))
		if c.verified {
			req.TLS = &tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{{s.Certificate()}}}
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+c.auth)
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, req)
		if w.Code != c.want || w.Body.Len() != 0 {
			t.Fatalf("got %d want %d", w.Code, c.want)
		}
	}
}
