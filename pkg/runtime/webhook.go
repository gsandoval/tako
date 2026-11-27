package runtime

import (
	"io"
	"net/http"

	tako "github.com/gsandoval/tako"
)

const maxWebhookBodyBytes = 2 << 20 // 2 MiB hard cap for inbound signed webhooks.

// WithPathParams records route path parameter names so WebhookHandler can
// populate WebhookReq.Params using net/http Request.PathValue.
func WithPathParams(names ...string) HandlerOption {
	return func(c *handlerConf) {
		if len(names) > 0 {
			c.pathParams = append(c.pathParams, names...)
		}
	}
}

// WebhookHandler adapts a tako.Webhook endpoint to net/http: it preserves the
// exact raw request body (capped at 2 MiB with 413 Payload Too Large) and
// headers for provider signature verification, skips browser cookie/CSRF
// checks, and never requires session authentication.
func WebhookHandler(e tako.Endpoint[tako.WebhookReq, struct{}], opts ...HandlerOption) http.Handler {
	var conf handlerConf
	for _, o := range opts {
		o(&conf)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqID := incomingRequestID(r)
		base, cancel := callContext(r, nil, reqID)
		defer cancel()
		ctx := &requestCtx{
			Context: base,
			log:     requestLogger(r, reqID),
			client:  clientOf(r),
			req:     requestOf(r),
		}

		runWithSafety(w, r, base, nil, reqID, false, conf, func(w http.ResponseWriter) {
			limited := io.LimitReader(r.Body, maxWebhookBodyBytes+1)
			body, err := io.ReadAll(limited)
			if err != nil {
				writeError(w, ctx, reqID, tako.Errorf(http.StatusBadRequest, "reading webhook body: %v", err))
				return
			}
			if len(body) > maxWebhookBodyBytes {
				writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{
					"error": "webhook payload exceeds 2 MiB limit",
				})
				return
			}

			var params map[string]string
			if len(conf.pathParams) > 0 {
				params = make(map[string]string, len(conf.pathParams))
				for _, name := range conf.pathParams {
					params[name] = r.PathValue(name)
				}
			}

			req := tako.WebhookReq{
				Body:    body,
				Headers: r.Header.Clone(),
				Params:  params,
				Query:   r.URL.Query(),
			}
			if _, err := e.Call(ctx, req); err != nil {
				writeError(w, ctx, reqID, err)
				return
			}
			writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
		})
	})
}
