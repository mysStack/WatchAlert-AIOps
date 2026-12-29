package console

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strings"
	"time"

	"watchAlert/internal/models"

	"github.com/zeromicro/go-zero/core/logc"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type Delivery struct {
	db                        *gorm.DB
	tenant, center, tokenFile string
	rules                     []string
	client                    *http.Client
}

type message struct {
	ID        string `gorm:"primaryKey;size:64"`
	Scope     string `gorm:"size:64;index:idx_console_due,priority:1"`
	RuleID    string `gorm:"size:160"`
	EventID   string `gorm:"size:160"`
	Recovered bool
	Payload   []byte `gorm:"type:blob"`
	State     string `gorm:"size:16;index:idx_console_due,priority:2"`
	Due       int64  `gorm:"index:idx_console_due,priority:3"`
	Attempts  int
	Result    string `gorm:"size:64"`
	CreatedAt time.Time
	UpdatedAt time.Time
}

func (message) TableName() string { return "console_outbox" }

func digest(parts ...any) string {
	data, _ := json.Marshal(parts)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
func (d *Delivery) scope() string { return digest(endpoint, d.tenant, d.center) }

// Disabled by default. Fail closed on invalid settings without stopping human alerts.
func Open(db *gorm.DB) (*Delivery, error) {
	switch os.Getenv("WA_CONSOLE_ENABLED") {
	case "", "false":
		return nil, nil
	case "true":
	default:
		return nil, badConfig
	}
	d := &Delivery{db: db, tenant: os.Getenv("WA_CONSOLE_TENANT"), center: os.Getenv("WA_CONSOLE_CENTER"),
		tokenFile: os.Getenv("WA_CONSOLE_TOKEN_FILE"), rules: strings.Split(os.Getenv("WA_CONSOLE_RULES"), ",")}
	if !idPattern.MatchString(d.tenant) || !idPattern.MatchString(d.center) {
		return nil, badConfig
	}
	for _, r := range d.rules {
		if !idPattern.MatchString(r) {
			return nil, badConfig
		}
	}
	ca, err := os.ReadFile(os.Getenv("WA_CONSOLE_CA_FILE"))
	if err != nil {
		return nil, badConfig
	}
	if d.client, err = secureClient(ca); err != nil {
		return nil, err
	}
	if _, err = readToken(d.tokenFile); err != nil {
		return nil, err
	}
	if err = db.AutoMigrate(&message{}); err != nil {
		return nil, errors.New("console outbox migration failed")
	}
	return d, nil
}

func (d *Delivery) Accepts(fc models.FaultCenter, e *models.AlertCurEvent) bool {
	if d == nil || fc.ID != d.center || fc.TenantId != d.tenant ||
		fc.RecoverNotify == nil || !*fc.RecoverNotify {
		return false
	}
	return d.allowed(e)
}

func (d *Delivery) allowed(e *models.AlertCurEvent) bool {
	if e == nil || e.TenantId != d.tenant || e.FaultCenterId != d.center {
		return false
	}
	for _, rule := range d.rules {
		if e.RuleId == rule {
			return true
		}
	}
	return false
}

// Recovery history and the machine notice must commit together. An existing
// outbox key proves this cycle/direction was already durably recorded.
func (d *Delivery) Record(ctx context.Context, e *models.AlertCurEvent, history *models.AlertHisEvent) (bool, error) {
	if !d.allowed(e) {
		return false, errors.New("unapproved console scope")
	}
	if e.IsRecovered != (history != nil) {
		return false, errors.New("history mismatch")
	}
	m := message{Scope: d.scope(), RuleID: e.RuleId, EventID: e.EventId, Recovered: e.IsRecovered, State: "pending"}
	m.ID = digest(m.Scope, e.RuleId, e.EventId, e.FirstTriggerTime, e.IsRecovered)
	payload, err := envelope(e)
	if err != nil {
		m.State = "failed"
		m.Result = "invalid_event"
	} else {
		m.Payload = payload
	}
	fresh := false
	err = d.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		result := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&m)
		if result.Error != nil {
			return result.Error
		}
		fresh = result.RowsAffected == 1
		if fresh && history != nil {
			return tx.Create(history).Error
		}
		return nil
	})
	return fresh && err == nil, err
}

const maxAttempts = 6

// A conditional update leases the row. A crash makes it eligible again after
// 30 seconds. A stale attempt cannot finalize a newer lease.
func (d *Delivery) step(ctx context.Context, now int64) (bool, error) {
	db := d.db.WithContext(ctx)
	var m message
	result := db.Where("scope = ? AND rule_id IN ? AND state = ? AND due <= ?", d.scope(), d.rules, "pending", now).
		Order("due, created_at, id").Limit(1).Find(&m)
	if result.Error != nil || result.RowsAffected == 0 {
		return false, result.Error
	}
	lease := db.Model(&message{}).Where("id = ? AND state = ? AND attempts = ? AND due <= ?", m.ID, "pending", m.Attempts, now).
		Updates(map[string]any{"attempts": m.Attempts + 1, "due": now + 30})
	if lease.Error != nil || lease.RowsAffected == 0 {
		return false, lease.Error
	}
	code, retry := "lease_exhausted", false
	if m.Attempts < maxAttempts {
		code, retry = d.send(ctx, m.Payload)
	}
	state := "failed"
	updates := map[string]any{"result": code}
	if code == "ok" {
		state = "delivered"
		updates["payload"] = nil
	} else if retry && m.Attempts+1 < maxAttempts {
		state = "pending"
		updates["due"] = time.Now().Unix() + (5 << m.Attempts)
	}
	updates["state"] = state
	err := db.Model(&message{}).Where("id = ? AND attempts = ? AND state = ?", m.ID, m.Attempts+1, "pending").Updates(updates).Error
	if state == "failed" {
		logc.Errorf(ctx, "Console delivery failed id=%s reason=%s", m.ID, code)
	}
	return true, err
}

func (d *Delivery) Run(ctx context.Context) {
	defer d.client.CloseIdleConnections()
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			for i := 0; i < 32 && ctx.Err() == nil; i++ {
				found, err := d.step(ctx, time.Now().Unix())
				if err != nil {
					logc.Error(ctx, "Console outbox unavailable")
					break
				}
				if !found {
					break
				}
			}
		}
	}
}
