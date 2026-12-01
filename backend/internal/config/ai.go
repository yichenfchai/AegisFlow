package config

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// loadAI resolves the optional OpenAI-compatible provider. An empty
// AEGIS_AI_BASE_URL disables the feature; setting any other AEGIS_AI_* variable
// without it is a configuration error rather than a silent no-op.
func loadAI(c *Config) error {
	base := strings.TrimSpace(os.Getenv("AEGIS_AI_BASE_URL"))
	if base == "" {
		for _, key := range []string{"AEGIS_AI_MODEL", "AEGIS_AI_API_KEY", "AEGIS_AI_TIMEOUT", "AEGIS_AI_MAX_INPUT_BYTES"} {
			if strings.TrimSpace(os.Getenv(key)) != "" {
				return fmt.Errorf("%s requires AEGIS_AI_BASE_URL", key)
			}
		}
		return nil
	}
	parsed, err := url.Parse(base)
	if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return errors.New("AEGIS_AI_BASE_URL must be an absolute http(s) URL such as https://api.example.com/v1")
	}
	if parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return errors.New("AEGIS_AI_BASE_URL must not contain userinfo, query or fragment")
	}
	if parsed.Scheme == "http" && !isLoopbackHost(parsed.Hostname()) {
		return errors.New("AEGIS_AI_BASE_URL must use https unless the host is loopback")
	}
	model := strings.TrimSpace(os.Getenv("AEGIS_AI_MODEL"))
	if model == "" || len(model) > 128 || !singleLineText(model) || strings.ContainsAny(model, " \t") {
		return errors.New("AEGIS_AI_MODEL must be a non-empty single-line model id of at most 128 bytes without whitespace")
	}
	apiKey := os.Getenv("AEGIS_AI_API_KEY")
	if len(apiKey) > 4096 || !utf8.ValidString(apiKey) || strings.IndexFunc(apiKey, unicode.IsControl) >= 0 {
		return errors.New("AEGIS_AI_API_KEY must be at most 4096 bytes without control characters")
	}
	timeout, err := duration("AEGIS_AI_TIMEOUT", "30s")
	if err != nil {
		return err
	}
	if timeout < 5*time.Second || timeout > 2*time.Minute {
		return errors.New("AEGIS_AI_TIMEOUT must be between 5s and 2m")
	}
	maxInput, err := intInRange("AEGIS_AI_MAX_INPUT_BYTES", "65536", 4096, 262144)
	if err != nil {
		return err
	}
	c.AI = AIConfig{
		BaseURL:       strings.TrimRight(base, "/"),
		APIKey:        apiKey,
		Model:         model,
		Timeout:       timeout,
		MaxInputBytes: maxInput,
	}
	return nil
}

func singleLineText(value string) bool {
	return utf8.ValidString(value) && strings.IndexFunc(value, unicode.IsControl) < 0
}
