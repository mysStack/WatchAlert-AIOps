package eval

import (
	"os"
	"testing"
	"watchAlert/internal/models"
	"watchAlert/pkg/provider"
)

func (s *recoveryStore) GetEventFromCache(_, _, fp string) (models.AlertCurEvent, error) {
	if e := s.events[fp]; e != nil {
		return *e, nil
	}
	return models.AlertCurEvent{}, nil
}

// Optional integration fixture: an isolated VictoriaLogs with 800 recent
// _msg="aiops-fixture" rows and no _msg="aiops-empty" rows. This test only reads.
func TestVictoriaLogsAlertCycle(t *testing.T) {
	url := os.Getenv("W8T_TEST_VICTORIALOGS_URL")
	if url == "" {
		t.Skip("requires isolated VictoriaLogs fixture")
	}
	engine, rule, s := recoveryFixture()
	clear(s.events)
	s.pools.SetClient("vl", provider.VictoriaLogsProvider{URL: url, Ctx: engine.ctx.Ctx})
	rule.DatasourceType = provider.VictoriaLogsDsProviderName
	rule.VictoriaLogsConfig = models.VictoriaLogsConfig{LogScope: 10, Limit: 500}
	rule.LogEvalCondition = "> 600"
	rule.Severity = "P1"
	evaluate := func(q string) evaluation {
		rule.VictoriaLogsConfig.LogQL = q
		result := logs(engine.ctx, "vl", rule.DatasourceType, rule)
		if !result.complete {
			t.Fatalf("query failed: %s", q)
		}
		engine.finishEvaluation(rule, result)
		return result
	}
	var fp string
	for _, q := range []string{"_msg:=\"aiops-fixture\"", "_msg:=\"aiops-fixture\" | stats count()", "_msg:=\"aiops-fixture\" | stats count() as hits"} {
		result := evaluate(q)
		if len(result.active) != 1 {
			t.Fatalf("not firing: %s", q)
		}
		fp = result.active[0]
		if s.events[fp].Labels["value"] != 800 {
			t.Fatalf("wrong count: %v", s.events[fp].Labels["value"])
		}
		// Advance beyond the pre-alert duration without sleeping.
		s.events[fp].FirstTriggerTime -= 2
	}
	if s.events[fp].Status != models.StateAlerting {
		t.Fatal("not in alerting state")
	}
	evaluate("_msg:=\"aiops-empty\"")
	if s.events[fp].Status != models.StatePendingRecovery {
		t.Fatal("missing recovery window")
	}
	s.timers[fp] -= 120
	evaluate("_msg:=\"aiops-empty\"")
	if !s.events[fp].IsRecovered || s.recovered != 1 {
		t.Fatal("missing recovery")
	}
}
