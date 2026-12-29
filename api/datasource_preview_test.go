package api

import (
	"testing"
	"time"
	"watchAlert/internal/models"
	"watchAlert/internal/types"
	"watchAlert/pkg/provider"
)

func TestLogPreviewScope(t *testing.T) {
	r := &types.RequestSearchLogsContent{DatasourceId: "vl", Type: provider.VictoriaLogsDsProviderName}
	for _, tc := range []struct {
		tenant, id, kind string
		allowed          bool
	}{
		{"team", "vl", "VictoriaLogs", true},
		{"other", "vl", "VictoriaLogs", false},
		{"team", "else", "VictoriaLogs", false},
		{"team", "vl", "Loki", false},
	} {
		_, err := logPreviewSource("team", r, func(req interface{}) (interface{}, interface{}) {
			q := req.(*types.RequestDatasourceQuery)
			if q.TenantId != "team" || q.ID != "vl" {
				t.Fatalf("wrong source lookup: %+v", q)
			}
			return models.AlertDataSource{TenantId: tc.tenant, ID: tc.id, Type: tc.kind}, nil
		})
		if (err == nil) != tc.allowed {
			t.Errorf("case %+v: %v", tc, err)
		}
	}
	if _, err := logPreviewSource("", r, nil); err == nil {
		t.Fatal("accepted empty tenant")
	}
}

func TestVictoriaPreviewRange(t *testing.T) {
	now := time.Unix(1700000000, 0)
	for minutes, want := range map[int]int64{0: 900, 5: 300, 30: 1800} {
		opts := victoriaPreviewOptions(&types.RequestSearchLogsContent{LogScope: minutes}, "*", now)
		if opts.StartAt != now.Unix()-want || opts.EndAt != now.Unix() || opts.VictoriaLogs.Query != "*" {
			t.Fatal(opts)
		}
	}
}
