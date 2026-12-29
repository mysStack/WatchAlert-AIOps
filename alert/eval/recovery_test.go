package eval

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-redis/redis"
	"watchAlert/internal/cache"
	"watchAlert/internal/ctx"
	"watchAlert/internal/models"
	"watchAlert/pkg/provider"
)

// Exercise the real recovery state machine with an in-memory event and timer store.
type recoveryStore struct {
	cache.InterEntryCache
	cache.AlertCacheInterface
	cache.PendingRecoverCacheInterface
	cache.FaultCenterCacheInterface
	events    map[string]*models.AlertCurEvent
	timers    map[string]int64
	pools     *cache.ProviderPoolStore
	recovered int
}

func (s *recoveryStore) Alert() cache.AlertCacheInterface                   { return s }
func (s *recoveryStore) PendingRecover() cache.PendingRecoverCacheInterface { return s }
func (s *recoveryStore) FaultCenter() cache.FaultCenterCacheInterface       { return s }
func (s *recoveryStore) ProviderPools() *cache.ProviderPoolStore            { return s.pools }
func (s *recoveryStore) GetFaultCenterInfo(models.FaultCenterInfoCacheKey) models.FaultCenter {
	return models.FaultCenter{RecoverWaitTime: 60}
}
func (s *recoveryStore) GetAllEvents(models.AlertEventCacheKey) (map[string]*models.AlertCurEvent, error) {
	return s.events, nil
}
func (s *recoveryStore) PushAlertEvent(e *models.AlertCurEvent) {
	s.events[e.Fingerprint] = e
	if e.IsRecovered {
		s.recovered++
	}
}
func (s *recoveryStore) RemoveAlertEvent(_, _, fp string) { delete(s.events, fp) }
func (s *recoveryStore) Reset(tenant, rule string) error {
	if tenant != "t" || rule != "r" {
		panic("wrong timer scope")
	}
	clear(s.timers)
	return nil
}
func (s *recoveryStore) Get(_, _, fp string) (int64, error) {
	if v, ok := s.timers[fp]; ok {
		return v, nil
	}
	return 0, redis.Nil
}
func (s *recoveryStore) Set(_, _, fp string, at int64) { s.timers[fp] = at }
func (s *recoveryStore) Delete(_, _, fp string)        { delete(s.timers, fp) }

func recoveryFixture() (*AlertRule, models.AlertRule, *recoveryStore) {
	s := &recoveryStore{events: map[string]*models.AlertCurEvent{
		"a":     {RuleId: "r", Fingerprint: "a", EventId: "cycle", Status: models.StateAlerting},
		"other": {RuleId: "r2", Fingerprint: "other", Status: models.StateAlerting},
	}, timers: map[string]int64{}, pools: cache.NewClientPoolStore()}
	return &AlertRule{ctx: &ctx.Context{Ctx: context.Background(), Redis: s}}, models.AlertRule{TenantId: "t", RuleId: "r", FaultCenterId: "fc"}, s
}

func TestIncompleteEvaluationRestartsRecoveryWindow(t *testing.T) {
	engine, rule, s := recoveryFixture()
	normal := evaluation{complete: true}
	e := s.events["a"]
	engine.finishEvaluation(rule, evaluation{})
	if e.Status != models.StateAlerting || len(s.timers) != 0 {
		t.Fatal("failed query started recovery")
	}
	engine.finishEvaluation(rule, normal)
	if e.Status != models.StatePendingRecovery {
		t.Fatal("normal sample did not start recovery")
	}
	s.timers["a"] = time.Now().Unix() - 120
	engine.finishEvaluation(rule, evaluation{})
	engine.finishEvaluation(rule, evaluation{})
	if len(s.timers) != 0 || e.IsRecovered {
		t.Fatal("outage counted as healthy time")
	}
	engine.finishEvaluation(rule, normal)
	if e.IsRecovered || s.timers["a"] == 0 {
		t.Fatal("first good sample reused stale timer")
	}
	s.timers["a"] -= 120
	engine.finishEvaluation(rule, normal)
	engine.finishEvaluation(rule, normal)
	if e.Status != models.StateRecovered || s.recovered != 1 {
		t.Fatalf("status=%s recoveries=%d", e.Status, s.recovered)
	}
	if s.events["other"].Status != models.StateAlerting {
		t.Fatal("modified another rule")
	}
}

func TestPartialFailureAndReappearance(t *testing.T) {
	engine, rule, s := recoveryFixture()
	rule.DatasourceIdList = []string{"ok", "down"}
	engine.finishEvaluation(rule, evaluation{complete: true})
	s.timers["a"] -= 120
	s.events["pre"] = &models.AlertCurEvent{RuleId: "r", Fingerprint: "pre", Status: models.StatePreAlert}
	mixed := evaluateSources(rule, func(id string, _ models.AlertRule) evaluation {
		if id == "ok" {
			return evaluation{complete: true, active: []string{"b"}}
		}
		return evaluation{}
	})
	if mixed.complete || len(mixed.active) != 1 || mixed.active[0] != "b" {
		t.Fatal(mixed)
	}
	engine.finishEvaluation(rule, mixed)
	if s.events["pre"] == nil || s.events["a"].IsRecovered {
		t.Fatal("lost events on partial failure")
	}
	engine.finishEvaluation(rule, evaluation{complete: true, active: []string{"a"}})
	if e := s.events["a"]; e.Status != models.StateAlerting || e.EventId != "cycle" || len(s.timers) != 0 {
		t.Fatal("did not resume original alert")
	}
	if evaluateSources(models.AlertRule{}, nil).complete {
		t.Fatal("no sources must not recover events")
	}
}

func TestPrometheusEvaluation(t *testing.T) {
	for _, tc := range []struct {
		name     string
		code     int
		rows     string
		complete bool
	}{
		{"unavailable", 503, "", false},
		{"malformed", 200, "invalid", false},
		{"filtered-empty", 200, "", true},
		{"warning", 200, "", false},
		{"NaN", 200, "{\"metric\":{},\"value\":[1,\"NaN\"]}", false},
		{"normal", 200, "{\"metric\":{},\"value\":[1,\"1\"]}", true},
		{"truncated", 200, strings.Repeat("{\"metric\":{},\"value\":[1,\"1\"]},", maxSeriesPerQuery) + "{\"metric\":{},\"value\":[1,\"1\"]}", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			engine, rule, s := recoveryFixture()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.code)
				if tc.name == "warning" {
					fmt.Fprint(w, "{\"status\":\"success\",\"warnings\":[\"partial response\"],\"data\":{\"resultType\":\"vector\",\"result\":[]}}")
					return
				}
				fmt.Fprintf(w, "{\"status\":\"success\",\"data\":{\"resultType\":\"vector\",\"result\":[%s]}}", tc.rows)
			}))
			defer server.Close()
			client, err := provider.NewPrometheusClient(models.AlertDataSource{HTTP: models.HTTP{URL: server.URL, Timeout: 3}})
			if err != nil {
				t.Fatal(err)
			}
			s.pools.SetClient("prom", client)
			rule.PrometheusConfig = models.PrometheusConfig{PromQL: "up", Rules: []models.Rules{{Severity: "P1", Expr: "> 5"}}}
			result := metrics(engine.ctx, "prom", "Prometheus", rule)
			if result.complete != tc.complete || len(result.active) != 0 {
				t.Fatal(result)
			}
			engine.finishEvaluation(rule, result)
			if (s.events["a"].Status == models.StatePendingRecovery) != tc.complete {
				t.Fatal("incorrect recovery decision")
			}
		})
	}
}
