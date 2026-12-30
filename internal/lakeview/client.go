// Package lakeview calls the three Lakeview API routes an export needs: start a library
// export, poll it, and read one Video.
package lakeview

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// DefaultBaseURL is the production API address. Request paths, which start with /v1, are
// appended to it.
const DefaultBaseURL = "https://withlakeview.com/api"

// The exports rate limit is per token and per minute, so a few waits are enough to get through
// it. The same number of tries covers a dropped connection, a 5xx or an in-flight conflict.
const maxWaits = 5

type Client struct {
	baseURL   string
	token     string
	http      *http.Client
	UserAgent string
	// Sleep waits between retries: after a 429, a 5xx or a dropped connection.
	// Tests replace it so they don't sleep.
	Sleep func(context.Context, time.Duration) error
}

// Export is a library export as the API returns it. Manifest is nil until it has succeeded.
type Export struct {
	ID         string
	Status     string
	FailReason string
	PollAfter  time.Duration
	Manifest   *Manifest
}

type Manifest struct {
	Export struct {
		Scope            string   `json:"scope"`
		Tiers            []string `json:"tiers"`
		ExpiresInSeconds int      `json:"expires_in_seconds"`
	} `json:"export"`
	Counts struct {
		Videos  int `json:"videos"`
		Objects int `json:"objects"`
	} `json:"counts"`
	Videos  []Video        `json:"videos"`
	Objects []Object       `json:"objects"`
	Skipped []SkippedVideo `json:"skipped"`
}

type SkippedVideo struct {
	VideoID string `json:"video_id"`
	Title   string `json:"title"`
	Reason  string `json:"reason"`
}

type Video struct {
	ID          string  `json:"id"`
	Title       string  `json:"title"`
	Description *string `json:"description"`
}

type Object struct {
	VideoID  string  `json:"video_id"`
	Kind     string  `json:"kind"`
	Type     *string `json:"type"`
	Language *string `json:"language"`
	Key      string  `json:"key"`
	// URL is presigned and short-lived. It is not written to disk.
	URL string `json:"url,omitempty"`
}

// APIError is a non-2xx answer, with the first JSON:API error's detail when there is one.
type APIError struct {
	Status int
	Detail string
}

func (e *APIError) Error() string {
	if e.Detail == "" {
		return fmt.Sprintf("Lakeview answered %d", e.Status)
	}
	return fmt.Sprintf("Lakeview answered %d: %s", e.Status, e.Detail)
}

// IsStatus reports whether err is an APIError with that HTTP status.
func IsStatus(err error, status int) bool {
	var apiErr *APIError
	return errors.As(err, &apiErr) && apiErr.Status == status
}

func New(baseURL, token string) *Client {
	return &Client{
		baseURL:   strings.TrimRight(baseURL, "/"),
		token:     token,
		http:      &http.Client{Timeout: 60 * time.Second},
		UserAgent: "lakeview-export",
		Sleep:     Sleep,
	}
}

// CreateExport starts an export of the whole library. The idempotency key makes a retried
// request return the same export instead of starting a second one.
func (c *Client) CreateExport(ctx context.Context, tiers []string) (Export, error) {
	if tiers == nil {
		tiers = []string{}
	}
	body, err := json.Marshal(map[string][]string{"tiers": tiers})
	if err != nil {
		return Export{}, err
	}
	key := make([]byte, 16)
	_, _ = rand.Read(key)
	raw, err := c.do(ctx, http.MethodPost, "/v1/exports", body, hex.EncodeToString(key))
	if err != nil {
		return Export{}, err
	}
	return decodeExport(raw)
}

// GetExport polls an export. Each call signs the manifest's URLs again.
func (c *Client) GetExport(ctx context.Context, id string) (Export, error) {
	raw, err := c.do(ctx, http.MethodGet, "/v1/exports/"+url.PathEscape(id), nil, "")
	if err != nil {
		return Export{}, err
	}
	return decodeExport(raw)
}

// GetVideo returns the Video's API document as it came, so nothing the API adds later is lost.
func (c *Client) GetVideo(ctx context.Context, id string) (json.RawMessage, error) {
	return c.do(ctx, http.MethodGet, "/v1/videos/"+url.PathEscape(id), nil, "")
}

func (c *Client) do(ctx context.Context, method, path string, body []byte, idempotencyKey string) ([]byte, error) {
	for waits := 0; ; waits++ {
		req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+c.token)
		req.Header.Set("Accept", "application/vnd.api+json")
		req.Header.Set("User-Agent", c.UserAgent)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if idempotencyKey != "" {
			req.Header.Set("Idempotency-Key", idempotencyKey)
		}

		resp, err := c.http.Do(req)
		if err != nil {
			if ctx.Err() != nil || waits >= maxWaits {
				return nil, err
			}
			if err := c.Sleep(ctx, backoff(waits)); err != nil {
				return nil, err
			}
			continue
		}
		raw, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			return nil, err
		}

		if resp.StatusCode == http.StatusTooManyRequests && waits < maxWaits {
			if err := c.Sleep(ctx, retryAfter(resp.Header.Get("Retry-After"))); err != nil {
				return nil, err
			}
			continue
		}
		if resp.StatusCode < 300 {
			return raw, nil
		}
		code, detail := errorCodeAndDetail(raw)
		inFlight := resp.StatusCode == http.StatusConflict && code == "idempotency_conflict_in_flight"
		if (resp.StatusCode >= 500 || inFlight) && waits < maxWaits {
			if err := c.Sleep(ctx, backoff(waits)); err != nil {
				return nil, err
			}
			continue
		}
		return nil, &APIError{Status: resp.StatusCode, Detail: detail}
	}
}

// decodeExport reads the one JSON:API resource the API answers with. The wait before the next
// poll and the file list are attributes of it.
func decodeExport(raw []byte) (Export, error) {
	var doc struct {
		Data struct {
			ID         string `json:"id"`
			Attributes struct {
				Status string `json:"status"`
				Error  *struct {
					Reason *string `json:"reason"`
				} `json:"error"`
				PollAfterSeconds *int      `json:"poll_after_seconds"`
				Manifest         *Manifest `json:"manifest"`
			} `json:"attributes"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return Export{}, fmt.Errorf("reading the export: %w", err)
	}
	attrs := doc.Data.Attributes
	exp := Export{
		ID:       doc.Data.ID,
		Status:   attrs.Status,
		Manifest: attrs.Manifest,
	}
	if attrs.PollAfterSeconds != nil {
		exp.PollAfter = time.Duration(*attrs.PollAfterSeconds) * time.Second
	}
	if attrs.Error != nil && attrs.Error.Reason != nil {
		exp.FailReason = *attrs.Error.Reason
	}
	return exp, nil
}

func errorCodeAndDetail(raw []byte) (string, string) {
	var doc struct {
		Errors []struct {
			Code   string `json:"code"`
			Title  string `json:"title"`
			Detail string `json:"detail"`
		} `json:"errors"`
		Message string `json:"message"`
	}
	if json.Unmarshal(raw, &doc) != nil {
		return "", ""
	}
	if len(doc.Errors) > 0 {
		if doc.Errors[0].Detail != "" {
			return doc.Errors[0].Code, doc.Errors[0].Detail
		}
		return doc.Errors[0].Code, doc.Errors[0].Title
	}
	return "", doc.Message
}

func retryAfter(header string) time.Duration {
	if seconds, err := strconv.Atoi(header); err == nil && seconds > 0 {
		return time.Duration(seconds) * time.Second
	}
	return 10 * time.Second
}

// backoff is the wait before the next try after a dropped connection, a 5xx or an in-flight conflict.
func backoff(waits int) time.Duration {
	return time.Duration(waits+1) * 2 * time.Second
}

// Sleep waits for d, or returns ctx.Err() as soon as ctx is done.
func Sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
