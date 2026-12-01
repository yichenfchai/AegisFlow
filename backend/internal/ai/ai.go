// Package ai implements the optional OpenAI-compatible provider used for
// build diagnosis and deployment risk assessment.
//
// The client is deliberately small: one JSON chat-completions request per
// call, a bounded input, a bounded response, and strict validation of the
// model output. It has no retry loop and no background work; callers decide
// whether a failure blocks (gate mode) or only hides the advice (advisory).
package ai

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

// PromptVersion is stored with every result so a prompt change does not
// silently reuse an older diagnosis.
const PromptVersion = "2026-12-01"

var (
	// ErrUnavailable reports a transport, timeout or non-2xx provider failure.
	ErrUnavailable = errors.New("ai provider unavailable")
	// ErrInvalidResponse reports a response that is not the requested JSON.
	ErrInvalidResponse = errors.New("ai response invalid")
)

// Config is the resolved provider configuration. An empty BaseURL disables the
// feature entirely; the server registers no working AI route in that case.
type Config struct {
	BaseURL       string
	APIKey        string
	Model         string
	Timeout       time.Duration
	MaxInputBytes int
}

// Enabled reports whether the provider is configured.
func (c Config) Enabled() bool { return strings.TrimSpace(c.BaseURL) != "" }

// Client calls an OpenAI-compatible /chat/completions endpoint. Local servers
// (Ollama, vLLM, LM Studio) and cloud gateways share this protocol.
type Client struct {
	cfg  Config
	http *http.Client
}

// New builds the client. It returns nil when the provider is not configured, so
// callers can wire it unconditionally.
func New(cfg Config, tlsConfig *tls.Config) *Client {
	if !cfg.Enabled() {
		return nil
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if tlsConfig != nil {
		transport.TLSClientConfig = tlsConfig
	}
	return &Client{cfg: cfg, http: &http.Client{Timeout: cfg.Timeout, Transport: transport}}
}

// StageInfo is one build stage summary sent to the model.
type StageInfo struct {
	Name     string
	Status   string
	ExitCode *int
}

// LogLine is one already-redacted build log event.
type LogLine struct {
	Seq     int64
	Stream  string
	Message string
}

// BuildInfo is the bounded input of a diagnosis.
type BuildInfo struct {
	Number    int64
	Status    string
	Branch    string
	Stages    []StageInfo
	Logs      []LogLine
	Truncated bool
}

// Anchor points at one log event the model considers relevant.
type Anchor struct {
	Seq    int64  `json:"seq"`
	Reason string `json:"reason"`
}

// Diagnosis is the validated model output for one failed build.
type Diagnosis struct {
	Summary       string   `json:"summary"`
	LikelyCause   string   `json:"likelyCause"`
	Confidence    string   `json:"confidence"`
	Suggestions   []string `json:"suggestions"`
	Anchors       []Anchor `json:"anchors"`
	Model         string   `json:"model,omitempty"`
	PromptVersion string   `json:"promptVersion,omitempty"`
	CreatedAt     int64    `json:"createdAt,omitempty"`
}

// DeployInfo is the bounded input of a deployment risk assessment.
type DeployInfo struct {
	Project        string
	Environment    string
	Version        string
	BuildStatus    string
	ScanVerdict    string
	RequireReview  bool
	ReviewApproved bool
	ArtifactSHA256 string
}

// Assessment is the validated model output for one deployment.
type Assessment struct {
	RiskLevel       string   `json:"riskLevel"`
	Reasons         []string `json:"reasons"`
	MissingEvidence []string `json:"missingEvidence"`
	Model           string   `json:"model,omitempty"`
	PromptVersion   string   `json:"promptVersion,omitempty"`
	CreatedAt       int64    `json:"createdAt,omitempty"`
}

// Diagnose asks the model to explain one failed build. The returned anchors are
// filtered against the supplied log lines; the model cannot invent a line.
func (c *Client) Diagnose(ctx context.Context, build BuildInfo) (Diagnosis, error) {
	if c == nil {
		return Diagnosis{}, ErrUnavailable
	}
	input, err := json.Marshal(struct {
		Build BuildInfo `json:"build"`
	}{Build: boundBuild(build, c.cfg.MaxInputBytes)})
	if err != nil {
		return Diagnosis{}, err
	}
	content, err := c.complete(ctx, diagnosisSystem, string(input))
	if err != nil {
		return Diagnosis{}, err
	}
	var out Diagnosis
	if err = decodeObject(content, &out); err != nil {
		return Diagnosis{}, err
	}
	if err = validateDiagnosis(&out, build); err != nil {
		return Diagnosis{}, err
	}
	out.Model = c.cfg.Model
	out.PromptVersion = PromptVersion
	out.CreatedAt = time.Now().Unix()
	return out, nil
}

// Assess asks the model for a deployment risk level. It never decides by
// itself: the caller applies the project's aiMode policy.
func (c *Client) Assess(ctx context.Context, info DeployInfo) (Assessment, error) {
	if c == nil {
		return Assessment{}, ErrUnavailable
	}
	input, err := json.Marshal(struct {
		Deployment DeployInfo `json:"deployment"`
	}{Deployment: info})
	if err != nil {
		return Assessment{}, err
	}
	content, err := c.complete(ctx, assessmentSystem, string(input))
	if err != nil {
		return Assessment{}, err
	}
	var out Assessment
	if err = decodeObject(content, &out); err != nil {
		return Assessment{}, err
	}
	if err = validateAssessment(&out); err != nil {
		return Assessment{}, err
	}
	out.Model = c.cfg.Model
	out.PromptVersion = PromptVersion
	out.CreatedAt = time.Now().Unix()
	return out, nil
}

const diagnosisSystem = `你是 AegisFlow 的构建失败分析器。输入是构建状态、阶段和已脱敏的日志。
只输出一个 JSON 对象，不要输出 Markdown 或解释。字段：
{"summary":"一句话结论","likelyCause":"最可能的原因","confidence":"low|medium|high","suggestions":["最多 5 条可执行建议"],"anchors":[{"seq":日志事件序号,"reason":"为什么这一行相关"}]}
规则：
- anchors 的 seq 必须来自输入日志，不能编造；最多 5 条。
- 不确定时把 confidence 设为 low，不要假装确定。
- 用中文回答；不要复述密钥、令牌或整段日志。`

const assessmentSystem = `你是 AegisFlow 的部署风险评估器。输入是项目、环境、构建状态、扫描结论和门禁状态。
只输出一个 JSON 对象，不要输出 Markdown 或解释。字段：
{"riskLevel":"low|medium|high","reasons":["最多 6 条具体理由"],"missingEvidence":["最多 6 条缺失的证据"]}
规则：
- 证据不足时倾向 high，而不是默认 low。
- 不臆测输入之外的事实。
- 用中文回答；不要输出命令或凭据。`

func (c *Client) complete(ctx context.Context, system, user string) (string, error) {
	payload, err := json.Marshal(struct {
		Model       string    `json:"model"`
		Messages    []message `json:"messages"`
		Temperature float64   `json:"temperature"`
		MaxTokens   int       `json:"max_tokens"`
	}{
		Model: c.cfg.Model,
		Messages: []message{
			{Role: "system", Content: system},
			{Role: "user", Content: user},
		},
		Temperature: 0,
		MaxTokens:   1200,
	})
	if err != nil {
		return "", err
	}
	endpoint := strings.TrimRight(c.cfg.BaseURL, "/") + "/chat/completions"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if c.cfg.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.cfg.APIKey)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", fmt.Errorf("%w: read response: %v", ErrUnavailable, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("%w: provider returned %d", ErrUnavailable, resp.StatusCode)
	}
	var parsed struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err = json.Unmarshal(body, &parsed); err != nil || len(parsed.Choices) == 0 {
		return "", fmt.Errorf("%w: missing choices", ErrInvalidResponse)
	}
	return parsed.Choices[0].Message.Content, nil
}

type message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// decodeObject extracts the first JSON object from a model response, tolerating
// Markdown fences and short prose around it.
func decodeObject(content string, out any) error {
	start := strings.IndexByte(content, '{')
	end := strings.LastIndexByte(content, '}')
	if start < 0 || end <= start {
		return fmt.Errorf("%w: no JSON object", ErrInvalidResponse)
	}
	if err := json.Unmarshal([]byte(content[start:end+1]), out); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidResponse, err)
	}
	return nil
}

func validateDiagnosis(out *Diagnosis, build BuildInfo) error {
	out.Summary = oneLine(out.Summary)
	out.LikelyCause = oneLine(out.LikelyCause)
	if out.Summary == "" || out.LikelyCause == "" || len(out.Summary) > 2000 || len(out.LikelyCause) > 2000 {
		return fmt.Errorf("%w: summary or cause missing or too long", ErrInvalidResponse)
	}
	switch out.Confidence {
	case "low", "medium", "high":
	default:
		return fmt.Errorf("%w: confidence %q", ErrInvalidResponse, out.Confidence)
	}
	if len(out.Suggestions) > 5 {
		out.Suggestions = out.Suggestions[:5]
	}
	for i := range out.Suggestions {
		out.Suggestions[i] = oneLine(out.Suggestions[i])
		if out.Suggestions[i] == "" || len(out.Suggestions[i]) > 500 {
			return fmt.Errorf("%w: suggestion %d", ErrInvalidResponse, i)
		}
	}
	seqs := make(map[int64]bool, len(build.Logs))
	for _, line := range build.Logs {
		seqs[line.Seq] = true
	}
	filtered := out.Anchors[:0]
	for _, anchor := range out.Anchors {
		anchor.Reason = oneLine(anchor.Reason)
		if !seqs[anchor.Seq] || anchor.Reason == "" || len(anchor.Reason) > 300 {
			continue
		}
		filtered = append(filtered, anchor)
		if len(filtered) == 5 {
			break
		}
	}
	out.Anchors = filtered
	return nil
}

func validateAssessment(out *Assessment) error {
	switch out.RiskLevel {
	case "low", "medium", "high":
	default:
		return fmt.Errorf("%w: riskLevel %q", ErrInvalidResponse, out.RiskLevel)
	}
	if len(out.Reasons) == 0 {
		return fmt.Errorf("%w: reasons missing", ErrInvalidResponse)
	}
	if len(out.Reasons) > 6 {
		out.Reasons = out.Reasons[:6]
	}
	for i := range out.Reasons {
		out.Reasons[i] = oneLine(out.Reasons[i])
		if out.Reasons[i] == "" || len(out.Reasons[i]) > 300 {
			return fmt.Errorf("%w: reason %d", ErrInvalidResponse, i)
		}
	}
	if len(out.MissingEvidence) > 6 {
		out.MissingEvidence = out.MissingEvidence[:6]
	}
	for i := range out.MissingEvidence {
		out.MissingEvidence[i] = oneLine(out.MissingEvidence[i])
		if out.MissingEvidence[i] == "" || len(out.MissingEvidence[i]) > 300 {
			return fmt.Errorf("%w: missing evidence %d", ErrInvalidResponse, i)
		}
	}
	return nil
}

func oneLine(value string) string {
	value = strings.Join(strings.Fields(value), " ")
	if !utf8.ValidString(value) || len(value) > 4000 {
		return ""
	}
	return value
}

// boundBuild drops the oldest log lines and shortens overlong ones until the
// serialized input fits the configured budget. The newest lines are kept
// because failures usually surface at the end.
func boundBuild(build BuildInfo, maxBytes int) BuildInfo {
	if maxBytes <= 0 {
		maxBytes = 64 << 10
	}
	out := build
	out.Logs = append([]LogLine(nil), build.Logs...)
	for len(out.Logs) > 0 {
		encoded, err := json.Marshal(struct {
			Build BuildInfo `json:"build"`
		}{Build: out})
		if err == nil && len(encoded) <= maxBytes {
			break
		}
		out.Logs = out.Logs[1:]
		out.Truncated = true
	}
	for i := range out.Logs {
		if len(out.Logs[i].Message) > 1000 {
			out.Logs[i].Message = truncateUTF8(out.Logs[i].Message, 1000)
			out.Truncated = true
		}
		out.Logs[i].Message = scrub(out.Logs[i].Message)
	}
	return out
}

func truncateUTF8(value string, limit int) string {
	if len(value) <= limit {
		return value
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(value[cut]) {
		cut--
	}
	return value[:cut] + "…"
}

var (
	envSecret   = regexp.MustCompile(`(?i)(AEGIS_[A-Z0-9_]{1,64}=)\S+`)
	bearerToken = regexp.MustCompile(`(?i)\bBearer\s+[A-Za-z0-9._~+/=-]+`)
	basicToken  = regexp.MustCompile(`(?i)\bBasic\s+[A-Za-z0-9+/=]+`)
	pemBlock    = regexp.MustCompile(`(?s)-----BEGIN [^-]*PRIVATE KEY-----.*?-----END [^-]*PRIVATE KEY-----`)
)

// scrub is a final safety net for inputs that predate the build-log redactor or
// were assembled by a test. Logs are already redacted before they are stored.
func scrub(value string) string {
	value = pemBlock.ReplaceAllString(value, "[redacted-private-key]")
	value = envSecret.ReplaceAllString(value, "$1[redacted]")
	value = bearerToken.ReplaceAllString(value, "Bearer [redacted]")
	value = basicToken.ReplaceAllString(value, "Basic [redacted]")
	return value
}
