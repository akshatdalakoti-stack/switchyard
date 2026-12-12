package api

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/akshatdalakoti-stack/switchyard/internal/auth"
	"github.com/akshatdalakoti-stack/switchyard/internal/events"
	"github.com/akshatdalakoti-stack/switchyard/internal/middleware"
)

// revocableVerifier accepts its token until revoked is set.
type revocableVerifier struct{ revoked atomic.Bool }

func (v *revocableVerifier) Authenticate(context.Context, string) (auth.Session, error) {
	if v.revoked.Load() {
		return auth.Session{}, auth.ErrInvalidToken
	}
	return auth.Session{Principal: auth.Principal{UserID: uuid.New(), Role: auth.RoleViewer}}, nil
}

type quietHub struct{}

func (quietHub) Subscribe(int) (<-chan events.Envelope, func()) {
	return make(chan events.Envelope), func() {}
}

// A stream opened before a sign-out ends at the next heartbeat instead of
// running for as long as the client keeps it open.
func TestStreamEndsWhenTheSessionIsRevoked(t *testing.T) {
	prev := streamHeartbeat
	streamHeartbeat = 20 * time.Millisecond
	t.Cleanup(func() { streamHeartbeat = prev })

	v := &revocableVerifier{}
	r := gin.New()
	r.GET("/stream", middleware.Authenticate(v), streamHandler(quietHub{}))
	srv := httptest.NewServer(r)
	defer srv.Close()

	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/stream", nil)
	req.Header.Set("Authorization", "Bearer anything")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status %d", res.StatusCode)
	}

	// Still open across several heartbeats while the session is valid.
	time.Sleep(100 * time.Millisecond)
	v.revoked.Store(true)

	done := make(chan error, 1)
	go func() { _, err := io.Copy(io.Discard, res.Body); done <- err }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("stream still open 2s after the session was revoked")
	}
}
