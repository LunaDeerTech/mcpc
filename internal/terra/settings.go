package terra

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/LunaDeerTech/mcpc/internal/auth"
	"github.com/LunaDeerTech/mcpc/internal/store"
)

func (s *Server) getOAuthSettings(w http.ResponseWriter, r *http.Request) {
	auth.NoStore(w)
	settings, err := s.auth.OAuthSettings(r.Context())
	if err != nil {
		auth.JSON(w, http.StatusInternalServerError, map[string]string{"error": "无法读取 OAuth 配置，请重试。"})
		return
	}
	auth.JSON(w, http.StatusOK, settings)
}

func (s *Server) updateOAuthSettings(w http.ResponseWriter, r *http.Request) {
	auth.NoStore(w)
	// The array must be explicit. An empty list intentionally disables new
	// callbacks and CORS; a malformed request must not silently clear it.
	var request store.OAuthSettings
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil || request.AllowedHosts == nil {
		auth.JSON(w, http.StatusBadRequest, map[string]string{"error": "请提供允许的域名或 IP 列表。"})
		return
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		auth.JSON(w, http.StatusBadRequest, map[string]string{"error": "配置必须是单个 JSON 对象。"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), auth.OAuthDatabaseTimeout)
	defer cancel()
	settings, err := s.auth.UpdateOAuthSettings(ctx, request)
	if err != nil {
		if errors.Is(err, auth.ErrInvalidOAuthSettings) {
			auth.JSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		auth.JSON(w, http.StatusInternalServerError, map[string]string{"error": "无法保存 OAuth 配置，请重试。"})
		return
	}
	auth.JSON(w, http.StatusOK, settings)
}
