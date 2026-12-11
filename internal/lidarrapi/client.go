// Package lidarrapi talks to a Lidarr instance's own API (not the metadata API Tagarr serves): Tagarr uses it to
// delete artists and albums in Lidarr before deleting them in Tagarr.
package lidarrapi

import (
	"context"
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

// ErrNotConfigured: no Lidarr URL or API key is set.
var ErrNotConfigured = errors.New("lidarr is not connected (set its URL and API key in Settings)")

// Client is a Lidarr API v1 client.
type Client struct {
	BaseURL string // e.g. http://lidarr:8686
	APIKey  string
	HTTP    *http.Client
}

// New returns a client for baseURL; a nil client when either value is empty.
func New(baseURL, apiKey string) *Client {
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	apiKey = strings.TrimSpace(apiKey)
	if baseURL == "" || apiKey == "" {
		return nil
	}
	return &Client{BaseURL: baseURL, APIKey: apiKey, HTTP: &http.Client{Timeout: 30 * time.Second}}
}

// ValidURL checks a Lidarr base URL entered in the UI.
func ValidURL(s string) error {
	u, err := url.Parse(strings.TrimSpace(s))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("enter Lidarr's address, e.g. http://lidarr:8686")
	}
	return nil
}

// StatusError is a non-2xx answer.
type StatusError struct {
	Code int
	Body string
}

func (e *StatusError) Error() string {
	msg := strings.TrimSpace(e.Body)
	if len(msg) > 200 {
		msg = msg[:200] + "…"
	}
	switch e.Code {
	case http.StatusUnauthorized, http.StatusForbidden:
		return "lidarr refused the API key"
	}
	return fmt.Sprintf("lidarr answered %d: %s", e.Code, msg)
}

func (c *Client) do(ctx context.Context, method, path string, q url.Values, out any) error {
	if c == nil {
		return ErrNotConfigured
	}
	u := c.BaseURL + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("X-Api-Key", c.APIKey)
	req.Header.Set("Accept", "application/json")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("lidarr is unreachable: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return &StatusError{resp.StatusCode, string(body)}
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("lidarr answered something else than its API (is the URL right?): %w", err)
	}
	return nil
}

// Status is the part of /system/status Tagarr shows.
type Status struct {
	AppName string `json:"appName"`
	Version string `json:"version"`
}

// Test checks the connection and the key.
func (c *Client) Test(ctx context.Context) (Status, error) {
	var s Status
	err := c.do(ctx, http.MethodGet, "/api/v1/system/status", nil, &s)
	if err == nil && s.Version == "" {
		err = errors.New("lidarr answered something else than its API (is the URL right?)")
	}
	return s, err
}

type entry struct {
	ID              int    `json:"id"`
	ForeignArtistID string `json:"foreignArtistId"`
	ForeignAlbumID  string `json:"foreignAlbumId"`
}

// FindArtist returns Lidarr's ID of the artist with any of the foreign (Tagarr) IDs, or 0.
func (c *Client) FindArtist(ctx context.Context, foreignIDs ...string) (int, error) {
	var all []entry
	if err := c.do(ctx, http.MethodGet, "/api/v1/artist", nil, &all); err != nil {
		return 0, err
	}
	for _, a := range all {
		for _, id := range foreignIDs {
			if strings.EqualFold(a.ForeignArtistID, id) {
				return a.ID, nil
			}
		}
	}
	return 0, nil
}

// FindAlbum returns Lidarr's ID of the album with any of the foreign (Tagarr) IDs, or 0.
func (c *Client) FindAlbum(ctx context.Context, foreignIDs ...string) (int, error) {
	for _, id := range foreignIDs {
		var l []entry
		if err := c.do(ctx, http.MethodGet, "/api/v1/album", url.Values{"foreignAlbumId": {id}}, &l); err != nil {
			return 0, err
		}
		for _, a := range l {
			if strings.EqualFold(a.ForeignAlbumID, id) {
				return a.ID, nil
			}
		}
	}
	return 0, nil
}

func deleteQuery(deleteFiles bool) url.Values {
	return url.Values{"deleteFiles": {strconv.FormatBool(deleteFiles)}, "addImportListExclusion": {"false"}}
}

// DeleteArtist deletes an artist (and its albums) in Lidarr; deleteFiles also removes its files on disk.
func (c *Client) DeleteArtist(ctx context.Context, id int, deleteFiles bool) error {
	return c.do(ctx, http.MethodDelete, "/api/v1/artist/"+strconv.Itoa(id), deleteQuery(deleteFiles), nil)
}

// DeleteAlbum deletes an album in Lidarr; deleteFiles also removes its files on disk.
func (c *Client) DeleteAlbum(ctx context.Context, id int, deleteFiles bool) error {
	return c.do(ctx, http.MethodDelete, "/api/v1/album/"+strconv.Itoa(id), deleteQuery(deleteFiles), nil)
}
