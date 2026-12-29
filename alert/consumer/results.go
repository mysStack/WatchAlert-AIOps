package consumer

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/go-redis/redis"
	"gorm.io/gorm"
	"watchAlert/alert/console"
	"watchAlert/internal/models"
	"watchAlert/pkg/medium"
)

// The dedicated result destination must still be selected by the live
// fault-center route. Never use a hook, severity or labels from a report.
func (c *Consume) resultRoute(fc models.FaultCenter, e *models.AlertCurEvent, id string) (models.AlertNotice, bool) {
	if !slices.Contains((&AlertGroups{}).getNoticeId(e, fc), id) {
		return models.AlertNotice{}, false
	}
	n, err := getNoticeData(c.ctx, e.TenantId, id)
	if err != nil || n.TenantId != e.TenantId || n.Uuid != id || len(n.Routes) != 1 {
		return models.AlertNotice{}, false
	}
	r := n.Routes[0]
	return n, r.NoticeType == "Slack" && r.Hook == medium.SlackMountedHook && len(getNoticeRoutes(n, e.Severity)) == 1
}

func (c *Consume) waitForResult(fc models.FaultCenter, e *models.AlertCurEvent) bool {
	if c.results == nil || !c.results.DeferP2 || e.Severity != "P2" || e.LastSendTime != 0 || e.IsRecovered {
		return false
	}
	ids := (&AlertGroups{}).getNoticeId(e, fc)
	if len(ids) != 1 || ids[0] != c.results.Notice {
		return false
	}
	if _, ok := c.resultRoute(fc, e, ids[0]); !ok {
		return false
	}
	return c.results.Wait(e, fc.GetRepeatNoticeInterval(e.Severity), time.Now())
}

func (c *Consume) resultEvent(r console.Result, center string) (models.AlertCurEvent, int) {
	e, err := c.ctx.Redis.Alert().GetEventFromCache(r.Tenant, center, r.Fingerprint)
	if err != nil && !errors.Is(err, redis.Nil) {
		return e, 503
	}
	if err == nil && (e.TenantId != r.Tenant || e.FaultCenterId != center || e.EventId != r.Event || e.RuleId != r.Rule ||
		e.Fingerprint != r.Fingerprint || e.FirstTriggerTime != r.Started) {
		return e, 409
	}
	if !r.Recovery() {
		if err != nil || e.Status != models.StateAlerting || e.IsRecovered {
			return e, 409
		}
		return e, 200
	}
	if err == nil && !e.IsRecovered {
		return e, 409
	}
	var h models.AlertHisEvent
	q := c.ctx.DB.DB().Where("tenant_id = ? AND fault_center_id = ? AND rule_id = ? AND event_id = ? AND first_trigger_time = ? AND fingerprint = ?", r.Tenant, center, r.Rule, r.Event, r.Started, r.Fingerprint).Limit(1).Find(&h)
	if q.Error != nil {
		return e, 503
	}
	if q.RowsAffected != 1 || h.RecoverTime < r.Started || h.RecoverTime < time.Now().Add(-24*time.Hour).Unix() ||
		h.TenantId != r.Tenant || h.FaultCenterId != center || h.RuleId != r.Rule || h.EventId != r.Event || h.Fingerprint != r.Fingerprint {
		return e, 409
	}
	return models.AlertCurEvent{TenantId: h.TenantId, FaultCenterId: center, RuleId: h.RuleId, EventId: h.EventId, Fingerprint: h.Fingerprint,
		FirstTriggerTime: h.FirstTriggerTime, RuleName: h.RuleName, Labels: h.Labels, Severity: h.Severity, IsRecovered: true, Status: models.StateRecovered}, 200
}

func (c *Consume) prepareResult(r console.Result, center, noticeID string) (func() error, int) {
	fc, err := c.ctx.DB.FaultCenter().Get(r.Tenant, center, "")
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, 409
	}
	if err != nil {
		return nil, 503
	}
	e, status := c.resultEvent(r, center)
	if status != 200 {
		return nil, status
	}
	if !c.delivery.Accepts(fc, &e) || isMutedEvent(&e, fc) {
		return nil, 403
	}
	n, ok := c.resultRoute(fc, &e, noticeID)
	if !ok {
		return nil, 403
	}
	p := medium.SendParams{TenantId: e.TenantId, EventId: e.EventId, RuleName: e.RuleName, Severity: e.Severity, IsRecovered: e.IsRecovered,
		NoticeId: n.Uuid, NoticeName: n.Name, NoticeType: "Slack", Hook: n.Routes[0].Hook, Content: resultContent(e, r)}
	return func() error { return medium.Sender(c.ctx, p) }, 200
}

func slackText(text string) string {
	b, _ := json.Marshal(map[string]any{"text": text, "mrkdwn": false, "unfurl_links": false, "unfurl_media": false, "link_names": false, "parse": "none"})
	return string(b)
}
func resultContent(e models.AlertCurEvent, r console.Result) string {
	title := map[string]string{"investigated": "AI 调查完成", "approval_required": "等待人工审批，未执行变更", "failed": "AI 调查失败，请人工接手", "timeout": "AI 调查超时，请人工接手", "verified_recovery": "监控已恢复，独立复核完成"}[r.Outcome]
	return slackText(fmt.Sprintf("【%s】%s · #%s\n结论　%s\n建议　%s\n证据编号　%s", e.Severity, title, e.EventId, r.Summary, r.Recommendation, r.Evidence))
}
