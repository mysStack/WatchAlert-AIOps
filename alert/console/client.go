// Package console delivers scoped WatchAlert events independently of human notices.
package console

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"watchAlert/internal/models"
	"watchAlert/pkg/tools"
)

const endpoint = "https://holmes-console-receiver.holmesgpt.svc:9443/integrations/watchalert/events"

var idPattern = regexp.MustCompile(`^[\p{L}\p{N}_.:/@-]{1,160}$`)
var tokenPattern = regexp.MustCompile(`^[A-Za-z0-9._~-]{32,256}$`)
var badConfig = errors.New("invalid console delivery configuration")

// No public CA fallback, proxy, user-controlled URL, headers or redirects.
func secureClient(ca []byte) (*http.Client, error) {
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca) {
		return nil, badConfig
	}
	config := &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	certFile, keyFile := os.Getenv("WA_CONSOLE_CLIENT_CERT_FILE"), os.Getenv("WA_CONSOLE_CLIENT_KEY_FILE")
	if certFile != "" || keyFile != "" {
		identity, err := tls.LoadX509KeyPair(certFile, keyFile)
		if err != nil {
			return nil, badConfig
		}
		config.Certificates = []tls.Certificate{identity}
	}
	transport := &http.Transport{
		TLSClientConfig: config,
		DialContext:     tools.DialChecked,
		IdleConnTimeout: 30 * time.Second, MaxIdleConnsPerHost: 2,
	}
	return &http.Client{Timeout: 5 * time.Second, Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, nil
}

func readToken(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", badConfig
	}
	s := strings.TrimSpace(string(raw))
	if !tokenPattern.MatchString(s) {
		return "", badConfig
	}
	return s, nil
}

func (d *Delivery) send(ctx context.Context, payload []byte) (string, bool) {
	token, err := readToken(d.tokenFile)
	if err != nil {
		return "credential", true
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return "request", false
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := d.client.Do(req)
	if err != nil {
		var certErr *tls.CertificateVerificationError
		if errors.As(err, &certErr) {
			return "tls_identity", false
		}
		return "transport", true
	}
	defer res.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 4096))
	if res.StatusCode == http.StatusOK {
		return "ok", false
	}
	return "http_" + strconv.Itoa(res.StatusCode), res.StatusCode >= 500 || res.StatusCode == 408 || res.StatusCode == 429
}

// Build a new envelope instead of serializing the full event or its labels.
func envelope(e *models.AlertCurEvent) ([]byte, error) {
	for _, s := range []string{e.TenantId, e.RuleId, e.EventId, e.Fingerprint, e.Severity} {
		if !idPattern.MatchString(s) {
			return nil, errors.New("invalid event identifier")
		}
	}
	if e.FirstTriggerTime <= 0 || e.LastEvalTime < e.FirstTriggerTime || e.LastEvalTime > 253402300799 ||
		(e.IsRecovered && (e.Status != models.StateRecovered || e.RecoverTime < e.FirstTriggerTime || e.RecoverTime > 253402300799)) ||
		(!e.IsRecovered && (e.Status != models.StateAlerting || e.RecoverTime != 0)) {
		return nil, errors.New("invalid event lifecycle")
	}
	labels := map[string]string{}
	for _, k := range []string{"namespace", "job", "node", "pod", "service"} {
		if v, ok := e.Labels[k].(string); ok && idPattern.MatchString(v) {
			labels[k] = v
		}
	}
	return json.Marshal(map[string]any{"alarm": map[string]any{
		"tenantId": e.TenantId, "eventId": e.EventId, "rule_id": e.RuleId,
		"fingerprint": e.Fingerprint, "severity": e.Severity, "status": e.Status,
		"is_recovered": e.IsRecovered, "first_trigger_time": e.FirstTriggerTime,
		"last_eval_time": e.LastEvalTime, "recover_time": e.RecoverTime, "labels": labels,
	}})
}
