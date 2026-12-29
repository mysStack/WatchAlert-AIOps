package console

import (
	"context"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
	"watchAlert/internal/models"

	"github.com/zeromicro/go-zero/core/logc"
)

// Only a reference to an already delivered cycle and a publishable summary.
// No recipient, severity, mutating operation, routing labels or user credentials.
type Result struct {
	Tenant         string `json:"tenantId"`
	Rule           string `json:"rule_id"`
	Event          string `json:"eventId"`
	Started        int64  `json:"first_trigger_time"`
	Fingerprint    string `json:"fingerprint"`
	Outcome        string `json:"outcome"`
	Summary        string `json:"summary"`
	Recommendation string `json:"recommendation"`
	Evidence       string `json:"evidence_ref"`
}

var evidenceID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,96}$`)

func (r Result) Recovery() bool { return r.Outcome == "verified_recovery" }
func (r Result) valid() bool {
	for _, id := range []string{r.Tenant, r.Rule, r.Event, r.Fingerprint, r.Evidence} {
		if !idPattern.MatchString(id) {
			return false
		}
	}
	if !evidenceID.MatchString(r.Evidence) || r.Started <= 0 || r.Started > 253402300799 {
		return false
	}
	switch r.Outcome {
	case "investigated", "approval_required", "failed", "timeout", "verified_recovery":
	default:
		return false
	}
	for _, v := range []string{r.Summary, r.Recommendation} {
		if strings.ContainsFunc(v, func(ch rune) bool { return unicode.IsControl(ch) || unicode.Is(unicode.Cf, ch) }) || strings.TrimSpace(v) == "" || utf8.RuneCountInString(v) > 400 || strings.ContainsAny(v, "<>@\r\n\x00") {
			return false
		}
		for _, blocked := range []string{"://", "hooks.slack.com", "xoxb-", "xoxp-", "xoxa-", "xoxr-", "xoxs-", "bearer ", "-----begin", "password="} {
			if strings.Contains(strings.ToLower(v), blocked) {
				return false
			}
		}
	}
	return true
}

// A non-idempotent external destination cannot safely be retried after an
// ambiguous response. Retain only hashes, status and timestamps here.
type receipt struct {
	ID        string `gorm:"primaryKey;size:64"`
	BodyHash  string `gorm:"size:64"`
	State     string `gorm:"size:16"`
	CreatedAt time.Time
	UpdatedAt time.Time
}

func (receipt) TableName() string { return "console_result_receipts" }

type Results struct {
	d       *Delivery
	Notice  string
	DeferP2 bool
	token   string
	prepare func(Result, string, string) (func() error, int)
}

func (d *Delivery) receiptID(rule, event string, started int64, recovery bool) string {
	return digest(d.scope(), rule, event, started, "result", recovery)
}

// Wait only for the first ordinary notification. Never postpone on database
// failure, an invalid outbox row, failed delivery or uncertain Slack response.
func (s *Results) Wait(e *models.AlertCurEvent, repeatMinutes int, now time.Time) bool {
	if s == nil || !s.DeferP2 || e.IsRecovered || e.LastSendTime != 0 || e.Severity != "P2" || !s.d.allowed(e) {
		return false
	}
	var m message
	key := digest(s.d.scope(), e.RuleId, e.EventId, e.FirstTriggerTime, false)
	if s.d.db.Select("state", "created_at").Where("id = ?", key).Take(&m).Error != nil || m.State == "failed" {
		return false
	}
	var rec receipt
	id := s.d.receiptID(e.RuleId, e.EventId, e.FirstTriggerTime, false)
	q := s.d.db.Where("id = ?", id).Limit(1).Find(&rec)
	if q.Error != nil {
		return false
	}
	if q.RowsAffected == 0 {
		return now.Before(m.CreatedAt.Add(5 * time.Minute))
	}
	switch rec.State {
	case "sent":
		return now.Before(rec.UpdatedAt.Add(time.Duration(repeatMinutes) * time.Minute))
	case "sending":
		return now.Before(rec.CreatedAt.Add(20 * time.Second))
	}
	return false
}

func (s *Results) accept(ctx context.Context, r Result) int {
	d := s.d
	if !r.valid() {
		return 422
	}
	if !d.allowed(&models.AlertCurEvent{TenantId: r.Tenant, RuleId: r.Rule, FaultCenterId: d.center}) {
		return 403
	}
	db := d.db.WithContext(ctx)
	id := d.receiptID(r.Rule, r.Event, r.Started, r.Recovery())
	hash := digest(r)
	var old receipt
	q := db.Where("id = ?", id).Limit(1).Find(&old)
	if q.Error != nil {
		return 503
	}
	if q.RowsAffected != 0 {
		if old.BodyHash != hash {
			return 409
		}
		if old.State == "sent" {
			return 200
		}
		if old.State == "sending" && time.Since(old.CreatedAt) < 20*time.Second {
			return 503
		}
		return 409
	}
	var m message
	q = db.Select("state").Where("id = ?", digest(d.scope(), r.Rule, r.Event, r.Started, false)).Limit(1).Find(&m)
	if q.Error != nil {
		return 503
	}
	if q.RowsAffected == 0 || m.State == "failed" {
		return 409
	}
	if m.State != "delivered" {
		return 503
	}
	if !r.Recovery() {
		var count int64
		if db.Model(&message{}).Where("id = ?", digest(d.scope(), r.Rule, r.Event, r.Started, true)).Count(&count).Error != nil {
			return 503
		}
		if count != 0 {
			return 409
		}
	}
	send, status := s.prepare(r, d.center, s.Notice)
	if status != 200 {
		return status
	}
	row := receipt{ID: id, BodyHash: hash, State: "sending"}
	// An INSERT must actually win. An upsert can report one affected row
	// even on a duplicate when MySQL CLIENT_FOUND_ROWS is set.
	q = db.Create(&row)
	if q.Error != nil || q.RowsAffected != 1 {
		return 503
	}
	// Complete bookkeeping even if the caller has already disconnected.
	state := "sent"
	if send() != nil {
		state = "unknown"
	}
	done := d.db.Model(&receipt{}).Where("id = ? AND state = ?", id, "sending").Update("state", state)
	if done.Error != nil || done.RowsAffected != 1 {
		return 503
	}
	if state != "sent" {
		return 502
	}
	return 200
}

func (s *Results) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if req.Method != "POST" || req.URL.RequestURI() != "/integrations/console/results" {
		w.WriteHeader(404)
		return
	}
	if req.TLS == nil || len(req.TLS.VerifiedChains) == 0 || req.Header.Get("Origin") != "" || req.Header.Get("Cookie") != "" {
		w.WriteHeader(403)
		return
	}
	auth := req.Header.Values("Authorization")
	if len(auth) != 1 || subtle.ConstantTimeCompare([]byte(auth[0]), []byte("Bearer "+s.token)) != 1 {
		w.WriteHeader(401)
		return
	}
	media, _, err := mime.ParseMediaType(req.Header.Get("Content-Type"))
	if err != nil || media != "application/json" || req.Header.Get("Content-Encoding") != "" {
		w.WriteHeader(415)
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, req.Body, 8192))
	if err != nil {
		w.WriteHeader(413)
		return
	}
	var r Result
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if !utf8.Valid(raw) || dec.Decode(&r) != nil || dec.Decode(new(any)) != io.EOF {
		w.WriteHeader(400)
		return
	}
	w.WriteHeader(s.accept(req.Context(), r))
}

func (d *Delivery) StartResults(ctx context.Context, prepare func(Result, string, string) (func() error, int)) (*Results, error) {
	if os.Getenv("WA_RESULTS_ENABLED") != "true" {
		return nil, nil
	}
	if d == nil || prepare == nil {
		return nil, badConfig
	}
	get := func(name string) string { return os.Getenv("WA_RESULTS_" + name) }
	token, err := readToken(get("TOKEN_FILE"))
	forward, e := readToken(d.tokenFile)
	if err != nil || e != nil || token == forward || !idPattern.MatchString(get("NOTICE")) {
		return nil, badConfig
	}
	cert, err := tls.LoadX509KeyPair(get("CERT_FILE"), get("KEY_FILE"))
	if err != nil {
		return nil, badConfig
	}
	ca, err := os.ReadFile(get("CLIENT_CA_FILE"))
	pool := x509.NewCertPool()
	if err != nil || !pool.AppendCertsFromPEM(ca) {
		return nil, badConfig
	}
	if err = d.db.AutoMigrate(&receipt{}); err != nil {
		return nil, err
	}
	s := &Results{d: d, Notice: get("NOTICE"), DeferP2: get("DEFER_P2") == "true", token: token, prepare: prepare}
	srv := &http.Server{Handler: s, ReadHeaderTimeout: 3 * time.Second, ReadTimeout: 6 * time.Second, WriteTimeout: 20 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 8192,
		TLSConfig: &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{cert}, ClientCAs: pool, ClientAuth: tls.RequireAndVerifyClientCert}}
	ln, err := net.Listen("tcp", ":9444")
	if err != nil {
		return nil, err
	}
	go func() {
		<-ctx.Done()
		stop, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = srv.Shutdown(stop)
	}()
	go func() {
		if err := srv.ServeTLS(ln, "", ""); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logc.Error(ctx, "WatchAlert result listener stopped")
		}
	}()
	return s, nil
}
