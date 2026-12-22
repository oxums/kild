// Package fixture is testdata/README.md in Go.
package fixture

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"
)

func or(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func Handle(w http.ResponseWriter, r *http.Request) {
	fmt.Println("called", r.URL.Path)
	switch r.URL.Path {
	case "/headers":
		w.Header().Set("x-one", "1")
		w.Header().Add("set-cookie", "a=1")
		w.Header().Add("set-cookie", "b=2")
		w.Header().Set("content-type", "text/plain")
		w.WriteHeader(201)
		io.WriteString(w, "made")
	case "/empty":
		w.WriteHeader(204)
	case "/throw":
		panic(errors.New("boom"))
	case "/stream", "/cut":
		w.Header().Set("content-type", "text/plain")
		io.WriteString(w, "one\n")
		w.(http.Flusher).Flush()
		if r.URL.Path == "/cut" {
			time.Sleep(100 * time.Millisecond)
			panic("cut here")
		}
		time.Sleep(time.Second)
		io.WriteString(w, "two\n")
	case "/early":
		io.WriteString(w, "one\n")
		panic("too early")
	case "/slow":
		time.Sleep(time.Second)
		io.WriteString(w, "done")
	default:
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("content-type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"method": r.Method, "path": r.URL.Path, "query": r.URL.RawQuery, "body": string(body),
			"trigger": or(r.Header.Get("x-kild-trigger")), "token": or(os.Getenv("KILD_TRIGGER_TOKEN")), "greeting": os.Getenv("GREETING")})
	}
}

func Scheduled(_ context.Context, event struct {
	Cron          string
	ScheduledTime int64
}) error {
	fmt.Println("scheduled", event.Cron, event.ScheduledTime)
	if event.Cron == "throw" {
		return errors.New("boom")
	}
	return nil
}

func Queue(_ context.Context, batch struct {
	Queue    string
	Messages []struct {
		ID       string
		Attempts int
		Body     struct{ Retry, Throw bool }
	}
}) (retry []string, err error) {
	for _, m := range batch.Messages {
		fmt.Println("message", m.ID, m.Attempts, "of", batch.Queue)
		if m.Body.Throw {
			return nil, errors.New("boom")
		}
		if m.Body.Retry {
			retry = append(retry, m.ID)
		}
	}
	return retry, nil
}
