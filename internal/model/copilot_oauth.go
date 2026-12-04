package model

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
)

const (
	// Public OAuth client ID used by OpenClaw's GitHub Copilot device flow.
	copilotClientID        = "Iv1.b507a08c87ecfe98"
	copilotVerificationURL = "https://github.com/login/device"
)

var (
	ErrCopilotLoginCancelled = errors.New("GitHub Copilot login cancelled")
	ErrCopilotDeviceExpired  = errors.New("GitHub Copilot device code expired; run login again")
	copilotUserCode          = regexp.MustCompile(`^[A-Z0-9]{4}-[A-Z0-9]{4}$`)
)

type copilotCredential struct {
	Token string `json:"access_token"`
}

func validCopilotToken(token string) bool {
	return len(token) > 0 && len(token) <= 4096 && strings.IndexFunc(token, func(r rune) bool {
		return r <= ' ' || r >= 127
	}) == -1
}

func (s *CopilotSession) Login(ctx context.Context, show func(address, code string) error) (err error) {
	defer func() {
		if errors.Is(err, context.Canceled) {
			err = ErrCopilotLoginCancelled
		}
	}()
	var device struct {
		Code     string `json:"device_code"`
		UserCode string `json:"user_code"`
		URL      string `json:"verification_uri"`
		Expires  int64  `json:"expires_in"`
		Interval int64  `json:"interval"`
	}
	if err := s.deviceForm(ctx, "/login/device/code", url.Values{
		"client_id": {copilotClientID}, "scope": {"read:user"},
	}, &device); err != nil {
		return fmt.Errorf("request GitHub device code: %w", err)
	}
	if !validCopilotToken(device.Code) || !copilotUserCode.MatchString(device.UserCode) ||
		device.Code == device.UserCode || device.URL != copilotVerificationURL ||
		device.Expires <= 0 || device.Expires > 86400 || device.Interval < 0 || device.Interval > 86400 {
		return errors.New("invalid GitHub device code response")
	}
	poll, cancel := context.WithTimeout(ctx, time.Duration(device.Expires)*time.Second)
	defer cancel()
	if err := show(copilotVerificationURL, device.UserCode); err != nil {
		return err
	}
	interval := device.Interval
	if interval == 0 {
		interval = 5
	}
	form := url.Values{
		"client_id":   {copilotClientID},
		"device_code": {device.Code},
		"grant_type":  {"urn:ietf:params:oauth:grant-type:device_code"},
	}
	for {
		select {
		case <-poll.Done():
		case <-time.After(time.Duration(interval) * time.Second):
		}
		if poll.Err() != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return ErrCopilotDeviceExpired
		}
		var response struct {
			Token    string `json:"access_token"`
			Type     string `json:"token_type"`
			Error    string `json:"error"`
			Interval int64  `json:"interval"`
		}
		if err := s.deviceForm(poll, "/login/oauth/access_token", form, &response); err != nil {
			if poll.Err() != nil && ctx.Err() == nil {
				return ErrCopilotDeviceExpired
			}
			return fmt.Errorf("poll GitHub device authorization: %w", err)
		}
		switch response.Error {
		case "authorization_pending":
			continue
		case "slow_down":
			if response.Interval > 86400 {
				return errors.New("invalid GitHub device authorization polling interval")
			}
			interval = max(interval+5, response.Interval)
			continue
		case "access_denied":
			return ErrCopilotLoginCancelled
		case "expired_token":
			return ErrCopilotDeviceExpired
		case "":
			if !validCopilotToken(response.Token) || !strings.EqualFold(response.Type, "bearer") {
				return errors.New("invalid GitHub OAuth token response")
			}
		default:
			return errors.New("GitHub rejected device authorization")
		}
		// Confirm access to the resolved account catalog without invoking a model.
		if _, err := s.catalog(ctx, response.Token); err != nil {
			return fmt.Errorf("verify GitHub Copilot account: %w", err)
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		return s.saveToken(ctx, response.Token)
	}
}

func (s *CopilotSession) checkState() error {
	if !filepath.IsAbs(s.state) {
		return errors.New("GitHub Copilot credential state requires an absolute path")
	}
	info, err := os.Lstat(s.state)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return errors.New("GitHub Copilot credential directory must be private")
	}
	return nil
}

func (s *CopilotSession) readToken() (string, error) {
	err := s.checkState()
	if errors.Is(err, os.ErrNotExist) {
		return "", ErrCopilotNotLoggedIn
	}
	if err != nil {
		return "", fmt.Errorf("open GitHub Copilot credential state: %w", err)
	}
	file, err := os.OpenFile(filepath.Join(s.state, "oauth.json"), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		return "", ErrCopilotNotLoggedIn
	}
	if err != nil {
		return "", errors.New("open GitHub Copilot credential file")
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		return "", errors.New("GitHub Copilot credential file must be private and regular")
	}
	var credential copilotCredential
	if decodeCopilotJSON(file, &credential) != nil || !validCopilotToken(credential.Token) {
		return "", ErrCopilotLoginExpired
	}
	return credential.Token, nil
}

func (s *CopilotSession) saveToken(ctx context.Context, token string) error {
	if err := os.MkdirAll(s.state, 0700); err != nil {
		return fmt.Errorf("create GitHub Copilot credential directory: %w", err)
	}
	if err := s.checkState(); err != nil {
		return fmt.Errorf("check GitHub Copilot credential directory: %w", err)
	}
	dir, err := os.Open(s.state)
	if err != nil {
		return errors.New("open GitHub Copilot credential directory")
	}
	defer dir.Close()
	file, err := os.CreateTemp(s.state, ".oauth-*")
	if err != nil {
		return errors.New("create GitHub Copilot credential file")
	}
	defer os.Remove(file.Name())
	err = json.NewEncoder(file).Encode(copilotCredential{Token: token})
	if err == nil {
		err = file.Sync()
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return errors.New("write GitHub Copilot credential file")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := os.Rename(file.Name(), filepath.Join(s.state, "oauth.json")); err != nil {
		return errors.New("replace GitHub Copilot credential file")
	}
	// Rename commits the new credential. A later directory sync cannot
	// make that replacement a failed login.
	_ = dir.Sync()
	return nil
}
