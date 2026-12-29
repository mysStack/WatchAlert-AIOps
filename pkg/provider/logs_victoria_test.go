package provider

import (
	"errors"
	"io"
	"strings"
	"testing"
	"testing/iotest"
)

func TestVictoriaLogsRead(t *testing.T) {
	line := "{\"_msg\":\"" + strings.Repeat("x", 70000) + "\"}\n"
	_, n, err := readVictoriaLogs(strings.NewReader(line))
	if err != nil || n != 1 {
		t.Fatalf("long line: %d %v", n, err)
	}
	for _, r := range []io.Reader{
		strings.NewReader(line + "{"),
		strings.NewReader("null"),
		io.MultiReader(strings.NewReader(line), iotest.ErrReader(io.ErrUnexpectedEOF)),
		strings.NewReader(strings.Repeat("x", 5<<20)),
	} {
		if _, n, err := readVictoriaLogs(r); err == nil || n != 0 {
			t.Fatal("incomplete response accepted")
		}
	}
}

func TestVictoriaAlertCount(t *testing.T) {
	opts := LogQueryOptions{StartAt: int64(100), EndAt: int64(200), VictoriaLogs: VictoriaLogs{Query: "error"}}
	calls := 0
	logs, n, err := victoriaAlertQuery(opts, func(q LogQueryOptions) (Logs, int, error) {
		calls++
		if q.StartAt != opts.StartAt || q.EndAt != opts.EndAt {
			t.Fatal("count changed time window")
		}
		if calls == 1 {
			if q.VictoriaLogs.Limit != 500 {
				t.Fatal(q)
			}
			return Logs{Message: make([]map[string]interface{}, 500)}, 500, nil
		}
		if q.VictoriaLogs.Query != "error\n| stats count() as w8t_total" || q.VictoriaLogs.Limit != 1 {
			t.Fatal(q)
		}
		return Logs{Message: []map[string]interface{}{{"w8t_total": "800"}}}, 1, nil
	})
	if err != nil || n != 800 || len(logs.Message) != 500 || calls != 2 {
		t.Fatalf("total=%d calls=%d err=%v", n, calls, err)
	}
}

func TestVictoriaAggregateCount(t *testing.T) {
	for _, tc := range []struct {
		query, key, value string
		want              int
	}{
		{"* | stats count()", "count(*)", "800", 800},
		{"* | stats count() as errors", "errors", "17", 17},
		{"* | stats count() as hits", "hits", "0", 0},
		{"* | stats count() as hits", "missing", "23", -1},
		{"* | stats count() as hits", "hits", "oops", -1},
		{"* | stats count() as hits", "hits", "-9", -1},
		{"error", "count", "100", 1},
	} {
		_, n, err := victoriaAlertQuery(LogQueryOptions{VictoriaLogs: VictoriaLogs{Query: tc.query}}, func(LogQueryOptions) (Logs, int, error) {
			return Logs{Message: []map[string]interface{}{{tc.key: tc.value}}}, 1, nil
		})
		if tc.want < 0 && err == nil || tc.want >= 0 && (err != nil || n != tc.want) {
			t.Errorf("%+v: got %d %v", tc, n, err)
		}
	}
}

func TestVictoriaFailedCountIsNotRecovery(t *testing.T) {
	_, _, err := victoriaAlertQuery(LogQueryOptions{VictoriaLogs: VictoriaLogs{Query: "error", Limit: 5}}, func(q LogQueryOptions) (Logs, int, error) {
		if q.VictoriaLogs.Query == "error" {
			return Logs{}, 5, nil
		}
		return Logs{}, 0, errors.New("timeout")
	})
	if err == nil {
		t.Fatal("accepted partial count")
	}
}
