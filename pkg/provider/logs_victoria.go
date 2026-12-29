package provider

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"time"
	"watchAlert/internal/models"
	"watchAlert/pkg/tools"

	"github.com/bytedance/sonic"

	"github.com/zeromicro/go-zero/core/logc"
)

type (
	VictoriaLogsProvider struct {
		URL            string         `json:"url"`
		Timeout        int64          `json:"timeout"`
		ExternalLabels map[string]any `json:"external_labels"`
		Ctx            context.Context
		Username       string            `json:"username"`
		Password       string            `json:"password"`
		Headers        map[string]string `json:"headers"`
	}
)

// NewVictoriaLogsClient 创建一个新的 VictoriaLogsProvider 实例。
func NewVictoriaLogsClient(ctx context.Context, datasource models.AlertDataSource) (LogsFactoryProvider, error) {
	return VictoriaLogsProvider{
		URL:            datasource.HTTP.URL,
		Timeout:        datasource.HTTP.Timeout,
		ExternalLabels: datasource.Labels,
		Username:       datasource.Auth.User,
		Password:       datasource.Auth.Pass,
		Ctx:            ctx,
		Headers:        datasource.HTTP.Headers,
	}, nil
}

func (v VictoriaLogsProvider) Query(options LogQueryOptions) (Logs, int, error) {
	curTime := time.Now()

	if options.StartAt == "" || options.StartAt == nil {
		options.StartAt = tools.ParserDuration(curTime, 30, "m").Unix()
	}

	if options.EndAt == "" || options.EndAt == nil {
		options.EndAt = curTime.Unix()
	}

	if options.VictoriaLogs.Limit == 0 {
		options.VictoriaLogs.Limit = 500
	}

	args := fmt.Sprintf("/select/logsql/query?query=%s&limit=%d&start=%d&end=%d", url.QueryEscape(options.VictoriaLogs.Query), options.VictoriaLogs.Limit, options.StartAt, options.EndAt)
	requestURL := v.URL + args

	var headers = make(map[string]string)
	for key, value := range v.Headers {
		headers[key] = value
	}
	for key, value := range tools.CreateBasicAuthHeader(v.Username, v.Password) {
		headers[key] = value
	}

	res, err := tools.Get(headers, requestURL, 10)
	if err != nil {
		return Logs{}, 0, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return Logs{}, 0, fmt.Errorf("VictoriaLogs HTTP %d", res.StatusCode)
	}
	return readVictoriaLogs(res.Body)
}

// Incomplete or malformed responses must not look like a successful empty query.
func readVictoriaLogs(body io.Reader) (Logs, int, error) {
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	logs := Logs{ProviderName: VictoriaLogsDsProviderName}
	for scanner.Scan() {
		if len(scanner.Bytes()) == 0 {
			continue
		}
		var row map[string]interface{}
		if err := sonic.Unmarshal(scanner.Bytes(), &row); err != nil || row == nil {
			return Logs{}, 0, fmt.Errorf("VictoriaLogs 返回无效的日志行")
		}
		logs.Message = append(logs.Message, row)
	}
	if err := scanner.Err(); err != nil {
		return Logs{}, 0, fmt.Errorf("读取 VictoriaLogs 响应失败: %w", err)
	}
	return logs, len(logs.Message), nil
}

var victoriaCount = regexp.MustCompile(`(?i)\|\s*stats\s+count\s*\(\s*\*?\s*\)(?:\s+(?:as\s+)?([a-z_][a-z_0-9]*))?\s*$`)

// QueryForAlert counts the whole time window without fetching every matching line.
func (v VictoriaLogsProvider) QueryForAlert(opts LogQueryOptions) (Logs, int, error) {
	return victoriaAlertQuery(opts, v.Query)
}

func victoriaAlertQuery(opts LogQueryOptions, query func(LogQueryOptions) (Logs, int, error)) (Logs, int, error) {
	if opts.VictoriaLogs.Limit <= 0 {
		opts.VictoriaLogs.Limit = 500
	}
	logs, rows, err := query(opts)
	if err != nil {
		return Logs{}, 0, err
	}
	if match := victoriaCount.FindStringSubmatch(opts.VictoriaLogs.Query); match != nil {
		return victoriaCountValue(logs, match[1])
	}
	if rows < opts.VictoriaLogs.Limit {
		return logs, rows, nil
	}

	// The sample hit its cap. Use the same time bounds for the server-side count.
	opts.VictoriaLogs.Query += "\n| stats count() as w8t_total"
	opts.VictoriaLogs.Limit = 1
	total, _, err := query(opts)
	if err != nil {
		return Logs{}, 0, err
	}
	_, n, err := victoriaCountValue(total, "w8t_total")
	if err != nil || n < rows {
		return Logs{}, 0, fmt.Errorf("VictoriaLogs 统计结果与样本不一致")
	}
	return logs, n, nil
}

func victoriaCountValue(logs Logs, field string) (Logs, int, error) {
	if len(logs.Message) != 1 {
		return Logs{}, 0, fmt.Errorf("VictoriaLogs 计数查询应返回一行")
	}
	row := logs.Message[0]
	if field == "" {
		for _, key := range []string{"count(*)", "count()", "count"} {
			if _, ok := row[key]; ok {
				field = key
				break
			}
		}
	}
	n, err := strconv.Atoi(fmt.Sprint(row[field]))
	if err != nil || n < 0 {
		return Logs{}, 0, fmt.Errorf("VictoriaLogs 计数字段无效")
	}
	return logs, n, nil
}

func (v VictoriaLogsProvider) Check() (bool, error) {
	var headers = make(map[string]string)
	for key, value := range v.Headers {
		headers[key] = value
	}
	for key, value := range tools.CreateBasicAuthHeader(v.Username, v.Password) {
		headers[key] = value
	}

	res, err := tools.Get(headers, v.URL+"/health", int(v.Timeout))
	if err != nil {
		return false, err
	}

	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		logc.Error(v.Ctx, fmt.Errorf("unhealthy status: %d", res.StatusCode))
		return false, fmt.Errorf("unhealthy status: %d", res.StatusCode)
	}
	return true, nil
}

func (v VictoriaLogsProvider) GetExternalLabels() map[string]interface{} {
	return v.ExternalLabels
}
