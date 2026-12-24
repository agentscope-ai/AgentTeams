package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// uploadAvatarMedia uploads avatar bytes to the Matrix media repository and
// returns the mxc:// content URI. The caller supplies the access token that is
// allowed to upload media on behalf of the avatar owner (the Worker's own
// token for Worker avatars, the Controller admin identity for Team avatars).
func uploadAvatarMedia(ctx context.Context, httpClient *http.Client, matrixServerURL, token, contentType string, data []byte) (string, error) {
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	filename := "avatar." + avatarFileExtension(contentType)
	target := strings.TrimRight(matrixServerURL, "/") + "/_matrix/media/v3/upload?filename=" + url.QueryEscape(filename)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(data))
	if err != nil {
		return "", fmt.Errorf("build media upload request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", contentType)
	resp, err := httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("upload avatar to Matrix: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return "", fmt.Errorf("Matrix media upload rejected (%d): %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var upload struct {
		ContentURI string `json:"content_uri"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&upload); err != nil {
		return "", fmt.Errorf("decode Matrix media upload: %w", err)
	}
	if !strings.HasPrefix(upload.ContentURI, "mxc://") {
		return "", fmt.Errorf("Matrix media upload returned no content URI")
	}
	return upload.ContentURI, nil
}
