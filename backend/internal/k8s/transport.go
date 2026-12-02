package k8s

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/yichenfchai/AegisFlow/backend/internal/auth"
)

func (s *Service) request(ctx context.Context, actor auth.Actor, id, method, path string, body []byte, contentType string) ([]byte, error) {
	cluster, creds, err := s.loadCredentials(ctx, actor, id)
	if err != nil {
		return nil, err
	}
	client, err := newClient(creds)
	if err != nil {
		return nil, err
	}
	request, err := http.NewRequestWithContext(ctx, method, cluster.APIServer+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	request.Header.Set("Authorization", "Bearer "+creds.Token)
	request.Header.Set("Accept", "application/json")
	if contentType != "" {
		request.Header.Set("Content-Type", contentType)
	}
	response, err := client.Do(request)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnavailable, trimText(err.Error(), 300))
	}
	defer response.Body.Close()
	payload, err := io.ReadAll(io.LimitReader(response.Body, maxResponseBytes))
	if err != nil {
		return nil, fmt.Errorf("%w: read response: %v", ErrUnavailable, err)
	}
	switch {
	case response.StatusCode >= 200 && response.StatusCode < 300:
		return payload, nil
	case response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden:
		return nil, ErrForbidden
	case response.StatusCode == http.StatusNotFound:
		return nil, ErrNotFound
	case response.StatusCode >= 400 && response.StatusCode < 500:
		return nil, fmt.Errorf("%w: kubernetes returned %d: %s", ErrValidation, response.StatusCode, trimText(string(payload), 300))
	default:
		return nil, fmt.Errorf("%w: kubernetes returned %d", ErrUnavailable, response.StatusCode)
	}
}

func (s *Service) ping(ctx context.Context, apiServer, token, caPEM string) error {
	client, err := newClient(credentials{Token: token, CAPEM: caPEM})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(apiServer, "/")+"/version", nil)
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", "Bearer "+token)
	response, err := client.Do(request)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrUnavailable, trimText(err.Error(), 300))
	}
	defer response.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 4096))
	if response.StatusCode != http.StatusOK {
		if response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden {
			return ErrForbidden
		}
		return fmt.Errorf("%w: /version returned %d", ErrUnavailable, response.StatusCode)
	}
	return nil
}

func newClient(creds credentials) (*http.Client, error) {
	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12}
	if creds.CAPEM != "" {
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM([]byte(creds.CAPEM)) {
			return nil, fmt.Errorf("%w: cluster CA is invalid", ErrValidation)
		}
		tlsConfig.RootCAs = pool
	}
	return &http.Client{
		Timeout:   requestTimeout,
		Transport: &http.Transport{TLSClientConfig: tlsConfig},
	}, nil
}
