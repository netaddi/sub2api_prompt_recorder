package viewer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"

	"prompt-recorder/internal/auditstore"
)

type recorderDeleter struct {
	endpoint  string
	authToken string
	client    *http.Client
}

func NewRecorderDeleter(rawURL, authToken string) (HistoryDeleter, error) {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return nil, fmt.Errorf("parse recorder admin URL: %w", err)
	}
	if parsed.Scheme != "http" || parsed.Host == "" ||
		(parsed.Path != "" && parsed.Path != "/") ||
		parsed.RawQuery != "" || parsed.Fragment != "" || parsed.User != nil {
		return nil, errors.New("recorder admin URL must be an HTTP origin")
	}
	hostname := parsed.Hostname()
	ip := net.ParseIP(hostname)
	if hostname != "localhost" && (ip == nil || !ip.IsLoopback()) {
		return nil, errors.New("recorder admin URL must use a loopback address")
	}
	if len(strings.TrimSpace(authToken)) < 32 {
		return nil, errors.New("recorder admin token must contain at least 32 characters")
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	return &recorderDeleter{
		endpoint:  strings.TrimRight(parsed.String(), "/"),
		authToken: strings.TrimSpace(authToken),
		client: &http.Client{
			Transport: transport,
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}, nil
}

func (d *recorderDeleter) DeleteRecord(ctx context.Context, id string) error {
	request, err := http.NewRequestWithContext(
		ctx,
		http.MethodDelete,
		d.endpoint+"/admin/records/"+url.PathEscape(id),
		nil,
	)
	if err != nil {
		return fmt.Errorf("create recorder deletion request: %w", err)
	}
	request.Header.Set("Authorization", "Bearer "+d.authToken)
	request.Header.Set("Accept", "application/json")
	response, err := d.client.Do(request)
	if err != nil {
		return fmt.Errorf("call recorder deletion endpoint: %w", err)
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(response.Body, 8<<10))

	switch response.StatusCode {
	case http.StatusNoContent:
		return nil
	case http.StatusNotFound:
		var apiError struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		if json.Unmarshal(body, &apiError) == nil && apiError.Error.Code == "record_not_found" {
			return auditstore.ErrNotFound
		}
		return errors.New("recorder deletion route was not found")
	case http.StatusBadRequest:
		return auditstore.ErrInvalidRecordID
	case http.StatusConflict:
		return auditstore.ErrLegacyArchives
	case http.StatusUnauthorized:
		return errors.New("recorder rejected deletion authorization")
	default:
		return fmt.Errorf("recorder deletion endpoint returned status %d", response.StatusCode)
	}
}

func (d *recorderDeleter) DeleteRecords(
	ctx context.Context,
	ids []string,
) (auditstore.DeleteResult, error) {
	body, err := json.Marshal(map[string]any{"record_ids": ids})
	if err != nil {
		return auditstore.DeleteResult{}, fmt.Errorf("encode recorder bulk deletion request: %w", err)
	}
	request, err := http.NewRequestWithContext(
		ctx,
		http.MethodPost,
		d.endpoint+"/admin/records/bulk-delete",
		bytes.NewReader(body),
	)
	if err != nil {
		return auditstore.DeleteResult{}, fmt.Errorf("create recorder bulk deletion request: %w", err)
	}
	request.Header.Set("Authorization", "Bearer "+d.authToken)
	request.Header.Set("Accept", "application/json")
	request.Header.Set("Content-Type", "application/json")
	response, err := d.client.Do(request)
	if err != nil {
		return auditstore.DeleteResult{}, fmt.Errorf("call recorder bulk deletion endpoint: %w", err)
	}
	defer response.Body.Close()
	responseBody, _ := io.ReadAll(io.LimitReader(response.Body, 8<<10))

	switch response.StatusCode {
	case http.StatusOK:
		var result auditstore.DeleteResult
		if err := json.Unmarshal(responseBody, &result); err != nil {
			return auditstore.DeleteResult{}, errors.New("recorder bulk deletion response was invalid")
		}
		return result, nil
	case http.StatusBadRequest:
		return auditstore.DeleteResult{}, auditstore.ErrInvalidDeleteSet
	case http.StatusConflict:
		return auditstore.DeleteResult{}, auditstore.ErrLegacyArchives
	case http.StatusUnauthorized:
		return auditstore.DeleteResult{}, errors.New("recorder rejected bulk deletion authorization")
	case http.StatusNotFound:
		return auditstore.DeleteResult{}, errors.New("recorder bulk deletion route was not found")
	default:
		return auditstore.DeleteResult{}, fmt.Errorf(
			"recorder bulk deletion endpoint returned status %d",
			response.StatusCode,
		)
	}
}
