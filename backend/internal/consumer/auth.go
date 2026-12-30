package consumer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/openeverest/plugin-audit/backend/internal/core"
)

// tokenRenewMargin renews the access token this long before it expires.
const tokenRenewMargin = time.Minute

const (
	tokenExchangeGrant  = "urn:ietf:params:oauth:grant-type:token-exchange"
	jwtSubjectTokenType = "urn:ietf:params:oauth:token-type:jwt"
)

// tokenSource returns the token the daemon calls the OpenEverest API with.
//
// It exchanges the pod-bound ServiceAccount token at tokenFile for a
// short-lived plugin workload token. The projected token is re-read on every
// call, so Kubernetes rotation and replacement are picked up immediately.
// Hosts without workload token exchange can use the legacy password grant.
//
// The login uses the password grant once and then renews the access token with the
// refresh token, which the server rotates on every use. Each password grant is
// recorded as a LoginSucceeded event, so logging in again on every renewal
// would fill the audit log with the daemon's own logins and hit the login rate
// limit. The password grant is only repeated when the refresh fails.
type tokenSource struct {
	tokenFile string
	apiURL    string
	// core is where apiURL came from, for the hints in errors.
	core     core.Location
	user     string
	password string
	http     *http.Client
	now      func() time.Time

	mu            sync.Mutex
	accessToken   string
	expiry        time.Time
	refreshToken  string
	accessSource  string
	subjectToken  string
	rejectedToken string
}

type tokenResponse struct {
	AccessToken  string `json:"access_token"`
	ExpiresIn    int    `json:"expires_in"`
	RefreshToken string `json:"refresh_token"`
}

type tokenRequestError struct {
	grant  string
	status int
	body   string
}

func (e *tokenRequestError) Error() string {
	return fmt.Sprintf("%s grant: HTTP %d: %s", e.grant, e.status, e.body)
}

// Token returns a valid access token.
func (s *tokenSource) Token(ctx context.Context) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	subjectToken, err := s.readSubjectToken()
	if err != nil {
		return "", err
	}
	if subjectToken != "" && subjectToken != s.rejectedToken &&
		(s.accessSource != "workload" || s.subjectToken != subjectToken ||
			!s.accessTokenValid()) {
		err := s.request(ctx, map[string]string{
			"grant_type":         tokenExchangeGrant,
			"subject_token":      subjectToken,
			"subject_token_type": jwtSubjectTokenType,
		})
		if err == nil {
			s.accessSource = "workload"
			s.subjectToken = subjectToken
			s.refreshToken = ""
			return s.accessToken, nil
		}
		var requestErr *tokenRequestError
		if errors.As(err, &requestErr) && requestErr.status == http.StatusUnauthorized && s.core.Namespace != "" {
			return "", fmt.Errorf("exchange the projected ServiceAccount token: %w; %s", err, s.core.AudienceHint())
		}
		if !errors.As(err, &requestErr) || requestErr.status != http.StatusBadRequest {
			return "", fmt.Errorf("exchange the projected ServiceAccount token: %w", err)
		}
		s.rejectedToken = subjectToken
		log.Printf("level=warn component=auth action=workload_exchange_unavailable reason=%q", err)
	}

	if s.accessTokenValid() {
		return s.accessToken, nil
	}
	if s.user == "" || s.password == "" {
		return "", fmt.Errorf("no usable plugin workload token at %s, and OPENEVEREST_USERNAME and OPENEVEREST_PASSWORD are not set", s.tokenFile)
	}
	if s.refreshToken != "" {
		err := s.request(ctx, map[string]string{
			"grant_type":    "refresh_token",
			"refresh_token": s.refreshToken,
		})
		if err == nil {
			return s.accessToken, nil
		}
		log.Printf("level=warn component=auth action=refresh_token_failed error=%q", err)
		s.refreshToken = ""
	}
	if err := s.request(ctx, map[string]string{
		"grant_type": "password",
		"username":   s.user,
		"password":   s.password,
	}); err != nil {
		return "", err
	}
	s.accessSource = "password"
	log.Printf("level=info component=auth action=login user=%q", s.user)
	return s.accessToken, nil
}

func (s *tokenSource) accessTokenValid() bool {
	return s.accessToken != "" && s.now().Before(s.expiry.Add(-tokenRenewMargin))
}

func (s *tokenSource) readSubjectToken() (string, error) {
	if s.tokenFile == "" {
		return "", nil
	}
	raw, err := os.ReadFile(s.tokenFile)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read the projected ServiceAccount token: %w", err)
	}
	return strings.TrimSpace(string(raw)), nil
}

// Invalidate drops the access token, e.g. after the API rejected it, so the
// next Token call renews it.
func (s *tokenSource) Invalidate() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.accessToken = ""
	s.accessSource = ""
}

func (s *tokenSource) request(ctx context.Context, body map[string]string) error {
	payload, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.apiURL+"/v1/auth/token", bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.http.Do(req)
	if err != nil {
		if s.core.URL != "" {
			return fmt.Errorf("%s grant: %w; %s", body["grant_type"], err, s.core.URLHint())
		}
		return fmt.Errorf("%s grant: %w", body["grant_type"], err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return &tokenRequestError{
			grant:  body["grant_type"],
			status: resp.StatusCode,
			body:   strings.TrimSpace(string(msg)),
		}
	}
	var tok tokenResponse
	if err := json.NewDecoder(resp.Body).Decode(&tok); err != nil {
		return fmt.Errorf("decode token response: %w", err)
	}
	if tok.AccessToken == "" {
		return fmt.Errorf("%s grant: no access_token in the response", body["grant_type"])
	}
	s.accessToken = tok.AccessToken
	s.expiry = s.now().Add(time.Duration(tok.ExpiresIn) * time.Second)
	s.refreshToken = tok.RefreshToken
	return nil
}
