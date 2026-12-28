package maxgo

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/netip"
	"net/textproto"
	"net/url"
	"strings"
	"syscall"
	"time"
)

// ErrTooLarge is returned for files over the size limit.
var ErrTooLarge = errors.New("file is too large")

// httpClient is used for all links received from MAX. Some of them come from other people's messages,
// so it refuses to connect to internal addresses, also after redirects and DNS lookups.
var httpClient = &http.Client{
	Timeout: 3 * time.Minute,
	Transport: &http.Transport{
		DialContext: (&net.Dialer{
			Timeout: 15 * time.Second,
			Control: func(_, address string, _ syscall.RawConn) error {
				addr, err := netip.ParseAddrPort(address)
				if err != nil || !isPublic(addr.Addr()) {
					return errors.New("refusing to connect to a non-public address")
				}
				return nil
			},
		}).DialContext,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 60 * time.Second,
		ForceAttemptHTTP2:     true,
		MaxIdleConnsPerHost:   4,
		IdleConnTimeout:       90 * time.Second,
	},
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) > 5 {
			return errors.New("too many redirects")
		} else if req.URL.Scheme != "https" {
			return errors.New("refusing a non-HTTPS redirect")
		}
		return nil
	},
}

var nonPublic = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("240.0.0.0/4"),
	// Prefixes that embed an IPv4 address: NAT64, 6to4 and Teredo.
	netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("2002::/16"),
	netip.MustParsePrefix("2001::/32"),
}

func isPublic(addr netip.Addr) bool {
	addr = addr.Unmap()
	if !addr.IsGlobalUnicast() || addr.IsPrivate() {
		return false
	}
	for _, prefix := range nonPublic {
		if prefix.Contains(addr) {
			return false
		}
	}
	return true
}

// do makes an HTTP request. Its errors don't contain the URL, because links to files work without a login.
func do(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme != "https" {
		return nil, errors.New("refusing a non-HTTPS link")
	}
	req.Header.Set("User-Agent", userAgent)
	resp, err := httpClient.Do(req)
	if err != nil {
		var netErr net.Error
		if ctxErr := req.Context().Err(); ctxErr != nil {
			return nil, ctxErr
		} else if errors.As(err, &netErr) && netErr.Timeout() {
			return nil, errors.New("file server request timed out")
		}
		return nil, errors.New("file server request failed")
	} else if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("file server returned HTTP %d", resp.StatusCode)
	}
	return resp, nil
}

// Download fetches a file of up to maxSize bytes.
func Download(ctx context.Context, link string, maxSize int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, link, nil)
	if err != nil {
		return nil, errors.New("malformed file link")
	}
	resp, err := do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.ContentLength > maxSize {
		return nil, ErrTooLarge
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxSize+1))
	if err != nil {
		return nil, fmt.Errorf("failed to download file: %w", err)
	} else if int64(len(data)) > maxSize {
		return nil, ErrTooLarge
	}
	return data, nil
}

// FileURL gets the link to a file.
func (c *Client) FileURL(ctx context.Context, chatID, messageID, fileID int64) (string, error) {
	resp, err := c.request(ctx, opFileURL, map[string]any{
		"fileId":    NewMaxID(fileID),
		"chatId":    NewMaxID(chatID),
		"messageId": NewMaxID(messageID),
	})
	if err != nil {
		return "", err
	} else if link := toStr(resp["url"]); link != "" {
		return link, nil
	}
	return "", errUnexpected
}

// VideoURL gets the link to the best available version of a video.
func (c *Client) VideoURL(ctx context.Context, chatID, messageID, videoID int64, token string) (string, error) {
	resp, err := c.request(ctx, opVideoURL, map[string]any{
		"videoId":   NewMaxID(videoID),
		"chatId":    NewMaxID(chatID),
		"messageId": NewMaxID(messageID),
		"token":     token,
	})
	if err != nil {
		return "", err
	}
	link := firstStr(resp, "MP4_1080", "MP4_720", "MP4_480", "MP4_360", "MP4_240", "MP4_144", "url")
	if link == "" {
		return "", errUnexpected
	}
	return link, nil
}

// UploadPhoto uploads an image and returns the attachment for Send.
func (c *Client) UploadPhoto(ctx context.Context, data []byte, mimeType string) (map[string]any, error) {
	resp, err := c.request(ctx, opPhotoUpload, map[string]any{"count": 1})
	if err != nil {
		return nil, err
	}
	link := toStr(resp["url"])
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	// The name is fixed, so that the original one can't break the header or leak.
	part, err := form.CreatePart(textproto.MIMEHeader{
		"Content-Disposition": {`form-data; name="file"; filename="image.` + strings.TrimPrefix(mimeType, "image/") + `"`},
		"Content-Type":        {mimeType},
	})
	if err != nil {
		return nil, err
	}
	_, _ = part.Write(data)
	_ = form.Close()
	respData, err := upload(ctx, link, &body, http.Header{
		"Content-Type": {form.FormDataContentType()},
		"Origin":       {origin},
		"Referer":      {origin + "/"},
	})
	if err != nil {
		return nil, err
	}
	var result struct {
		Photos map[string]struct {
			Token string `json:"token"`
		} `json:"photos"`
	}
	if json.Unmarshal(respData, &result) != nil {
		return nil, errUnexpected
	}
	for _, photo := range result.Photos {
		if photo.Token != "" {
			return map[string]any{"_type": "PHOTO", "photoToken": photo.Token}, nil
		}
	}
	return nil, errUnexpected
}

// UploadFile uploads a file and returns the attachment for Send.
func (c *Client) UploadFile(ctx context.Context, data []byte, name string) (map[string]any, error) {
	id, _, err := c.uploadRaw(ctx, opFileUpload, map[string]any{"count": 1}, "fileId", data, name)
	if err != nil {
		return nil, err
	}
	return map[string]any{"_type": "FILE", "fileId": NewMaxID(id)}, nil
}

// UploadVideo uploads a video and returns the attachment for Send.
func (c *Client) UploadVideo(ctx context.Context, data []byte, name string) (map[string]any, error) {
	id, token, err := c.uploadRaw(ctx, opVideoUpload, map[string]any{"count": 1}, "videoId", data, name)
	if err != nil {
		return nil, err
	}
	return map[string]any{"_type": "VIDEO", "videoId": NewMaxID(id), "token": token, "videoType": 0}, nil
}

// UploadVoice uploads an Ogg Opus recording and returns the attachment for Send.
// The wave is a list of amplitudes from 0 to 127.
func (c *Client) UploadVoice(ctx context.Context, data []byte, duration time.Duration, wave []byte) (map[string]any, error) {
	_, token, err := c.uploadRaw(ctx, opVideoUpload, map[string]any{
		"count": 1, "type": 2, "uploaderType": 1,
	}, "videoId", data, "voice.ogg")
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"_type": "AUDIO", "token": token, "duration": max(duration.Milliseconds(), 1000), "wave": wave,
	}, nil
}

func (c *Client) uploadRaw(ctx context.Context, opcode int16, params map[string]any, idField string, data []byte, name string) (int64, string, error) {
	if len(data) == 0 {
		return 0, "", errors.New("file is empty")
	}
	resp, err := c.request(ctx, opcode, params)
	if err != nil {
		return 0, "", err
	}
	list := toList(resp["info"])
	if len(list) == 0 {
		return 0, "", errUnexpected
	}
	info := toMap(list[0])
	id := toInt(info[idField])
	if id == 0 {
		return 0, "", errUnexpected
	}
	wait := c.expectReady(id)
	respData, err := upload(ctx, toStr(info["url"]), bytes.NewReader(data), http.Header{
		"Content-Type":        {"application/octet-stream"},
		"Content-Disposition": {"attachment; filename=" + url.PathEscape(name)},
		"Content-Range":       {fmt.Sprintf("bytes 0-%d/%d", len(data)-1, len(data))},
	})
	if err != nil {
		c.markReady(id)
		return 0, "", err
	}
	// The file server reports some errors with HTTP 200.
	var result map[string]any
	if json.Unmarshal(respData, &result) == nil {
		if code := firstStr(result, "error_data", "error_code", "error"); code != "" {
			c.markReady(id)
			return 0, "", &ServerError{Code: code}
		}
	}
	// Voice messages get no notification, for the others it usually comes right away.
	if params["type"] == nil {
		wait(ctx, 30*time.Second)
	} else {
		c.markReady(id)
	}
	return id, toStr(info["token"]), nil
}

func upload(ctx context.Context, link string, body io.Reader, headers http.Header) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, link, body)
	if err != nil {
		return nil, errors.New("malformed upload link")
	}
	req.Header = headers
	resp, err := do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	return io.ReadAll(io.LimitReader(resp.Body, 1<<20))
}
