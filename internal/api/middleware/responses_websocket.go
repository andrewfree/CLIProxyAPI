package middleware

import (
	"net/http"
	"strings"
)

// IsResponsesWebsocketUpgrade matches upgrade attempts on either Responses route.
// Tracking rejected handshakes also allows request logging to report their errors.
func IsResponsesWebsocketUpgrade(req *http.Request) bool {
	if req == nil || req.URL == nil {
		return false
	}
	if req.URL.Path != "/v1/responses" && req.URL.Path != "/backend-api/codex/responses" {
		return false
	}
	for _, value := range req.Header.Values("Upgrade") {
		for _, token := range strings.Split(value, ",") {
			if strings.EqualFold(strings.TrimSpace(token), "websocket") {
				return true
			}
		}
	}
	return false
}
