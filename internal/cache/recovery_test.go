package cache

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/go-redis/redis"
	"watchAlert/internal/models"
)

func TestRecoveredCycleCompareDelete(t *testing.T) {
	dir := os.Getenv("WA_ISOLATED_TEST_DIR")
	if dir == "" {
		t.Skip("requires disposable local Redis socket")
	}
	rc := redis.NewClient(&redis.Options{Network: "unix", Addr: filepath.Join(dir, "cache.sock")})
	defer rc.Close()
	cache := newAlertCacheInterface(rc)
	old := models.AlertCurEvent{TenantId: "test", FaultCenterId: "isolated", RuleId: "rule", EventId: "a", Fingerprint: "same", FirstTriggerTime: 123, IsRecovered: true, Status: models.StateRecovered}
	current := old
	current.EventId = "b"
	current.FirstTriggerTime = 456
	cache.PushAlertEvent(&current)
	if err := cache.RemoveRecoveredEvent(&old); err != nil {
		t.Fatal(err)
	}
	if got, err := cache.GetEventFromCache("test", "isolated", "same"); err != nil || got.EventId != "b" {
		t.Fatal("new cycle lost")
	}
	if err := cache.RemoveRecoveredEvent(&current); err != nil {
		t.Fatal(err)
	}
	if _, err := cache.GetEventFromCache("test", "isolated", "same"); err != redis.Nil {
		t.Fatal("cache not cleared")
	}
}
