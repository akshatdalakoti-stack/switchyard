package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/akshatdalakoti-stack/switchyard/internal/events"
	"github.com/akshatdalakoti-stack/switchyard/internal/middleware"
)

// streamHeartbeat is how often the stream sends a keep-alive comment and
// re-checks the caller's session. A variable so tests can shorten it.
var streamHeartbeat = 15 * time.Second

// EventSubscriber is the subset of *events.Hub the stream handler uses.
type EventSubscriber interface {
	Subscribe(buffer int) (<-chan events.Envelope, func())
}

// stream handles GET /api/v1/events/stream: a Server-Sent Events feed of
// payment events as they are consumed from Kafka, for the live dashboard.
//
// It is best-effort and live-only (no replay): a slow client may miss
// events, and a reconnecting client starts from "now". The durable record
// is Kafka and the event_log table.
//
// @Summary      Live event stream (Server-Sent Events)
// @Description  text/event-stream of PaymentCreated, PaymentProcessed, PaymentFailed, FraudDetected and PaymentRefunded events, delivered from the Kafka consumer. A comment line is sent every 15s as a heartbeat; the session is re-checked at each one, so the stream ends within 15s of a sign-out, deactivation or role change. Use fetch() with an Authorization header (EventSource cannot set headers).
// @Tags         events
// @Produce      text/event-stream
// @Security     BearerAuth
// @Success      200  {string}  string  "event stream"
// @Router       /api/v1/events/stream [get]
func streamHandler(hub EventSubscriber) gin.HandlerFunc {
	return func(c *gin.Context) {
		// The server's WriteTimeout would otherwise cut the stream after 30s.
		rc := http.NewResponseController(c.Writer)
		_ = rc.SetWriteDeadline(time.Time{})

		ch, unsubscribe := hub.Subscribe(64)
		defer unsubscribe()

		h := c.Writer.Header()
		h.Set("Content-Type", "text/event-stream")
		h.Set("Cache-Control", "no-store")
		h.Set("Connection", "keep-alive")
		h.Set("X-Accel-Buffering", "no") // disable proxy buffering (nginx)
		c.Status(http.StatusOK)
		_, _ = fmt.Fprint(c.Writer, ": connected\n\n")
		_ = rc.Flush()

		heartbeat := time.NewTicker(streamHeartbeat)
		defer heartbeat.Stop()
		for {
			select {
			case <-c.Request.Context().Done():
				return
			case <-heartbeat.C:
				// The stream outlives the check made when it opened: end it
				// once the session is signed out or the user deactivated.
				// The client reconnects and gets its 401 (or 503).
				if err := middleware.Reauthenticate(c); err != nil {
					return
				}
				if _, err := fmt.Fprint(c.Writer, ": heartbeat\n\n"); err != nil {
					return
				}
			case e, ok := <-ch:
				if !ok {
					return
				}
				data, err := json.Marshal(e)
				if err != nil {
					continue
				}
				if _, err := fmt.Fprintf(c.Writer, "id: %s\nevent: %s\ndata: %s\n\n", e.ID, e.Type, data); err != nil {
					return
				}
			}
			if err := rc.Flush(); err != nil {
				return
			}
		}
	}
}
