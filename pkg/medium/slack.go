package medium

import (
	"bytes"
	"crypto/tls"
	"errors"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"
	"watchAlert/internal/models"
	"watchAlert/pkg/tools"
)

type SlackSender struct{}

func NewSlackSender() SendInter { return &SlackSender{} }

// Never put the webhook itself in the notice or audit log for this route.
const SlackMountedHook = "secret://slack/incoming"

var slackURL = regexp.MustCompile(`^https://hooks[.]slack[.]com/services/[A-Z0-9]+/[A-Z0-9]+/[A-Za-z0-9_-]+$`)
var slackClient = &http.Client{
	Timeout:       10 * time.Second,
	Transport:     &http.Transport{DialContext: tools.DialChecked, TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12}, IdleConnTimeout: 30 * time.Second},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func (f *SlackSender) Send(params SendParams) error {
	return f.post(params, tools.JsonMarshalToString(params.GetSendMsg()))
}

func (f *SlackSender) Test(params SendParams) error {
	return f.post(params, tools.JsonMarshalToString(models.SlackMsgTemplate{Text: RobotTestContent}))
}

func slackTarget(p SendParams) (string, error) {
	hook := p.Hook
	invalid := errors.New("invalid Slack destination or binding")
	if hook == SlackMountedHook {
		if p.TenantId == "" || p.TenantId != os.Getenv("WA_SLACK_TENANT") {
			return "", invalid
		}
		raw, err := os.ReadFile(os.Getenv("WA_SLACK_WEBHOOK_FILE"))
		if err != nil {
			return "", invalid
		}
		hook = strings.TrimSpace(string(raw))
	}
	if !slackURL.MatchString(hook) {
		return "", invalid
	}
	return hook, nil
}

func (f *SlackSender) post(p SendParams, content string) error {
	hook, err := slackTarget(p)
	if err != nil {
		return err
	}
	// URL errors contain the full credential. Never return or log them.
	res, err := slackClient.Post(hook, "application/json", bytes.NewBufferString(content))
	if err != nil {
		return errors.New("Slack HTTPS delivery not confirmed")
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, 64))
	if err != nil || res.StatusCode != http.StatusOK || strings.TrimSpace(string(body)) != "ok" {
		return errors.New("Slack did not confirm delivery")
	}
	return nil
}
