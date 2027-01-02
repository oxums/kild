// app.ts in Go: the same workflow with the same steps, and it says the same words.
package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	workflow "github.com/oxums/kild/sdk/workflows/go"
)

var (
	version string // "one" or "two", set by go build -ldflags
	replica = os.Getenv("KILD_REPLICA_ID")
)

func say(words ...any) (string, error) {
	res, err := http.Post(os.Getenv("NOTES"), "text/plain", strings.NewReader(strings.TrimSuffix(fmt.Sprintln(words...), "\n")))
	if err != nil {
		return "", err
	}
	defer res.Body.Close() //nolint:errcheck // it was only read
	b, err := io.ReadAll(res.Body)
	return string(b), err
}

var order = workflow.New("order", func(ctx context.Context, e workflow.Event) (any, error) {
	var in struct{ N int }
	if err := e.Decode(&in); err != nil {
		return nil, err
	}
	n := in.N
	given := func(name string, result any, err error) error {
		if err == nil {
			_, err = say("given", n, name, version, result)
		}
		return err
	}
	work := func(ctx context.Context, name string, d time.Duration) (string, error) {
		return workflow.Run(ctx, name, func(context.Context) (string, error) {
			id := rand.Text()[:8]
			try, err := say("ran", n, name, version, id, replica)
			if err != nil {
				return "", err
			}
			time.Sleep(d)
			if _, err := say("ended", n, name, version, id, replica); err != nil {
				return "", err
			}
			if name == "charge" && n%10 == 0 && try == "1" {
				return "", errors.New("the first try of every tenth order fails")
			}
			return id, nil
		})
	}
	id, err := work(ctx, "reserve", 200*time.Millisecond)
	if err := given("reserve", id, err); err != nil {
		return nil, err
	}
	var charge, mail string
	err = workflow.All(ctx,
		func(ctx context.Context) (err error) {
			charge, err = work(ctx, "charge", 300*time.Millisecond)
			return err
		},
		func(ctx context.Context) (err error) { mail, err = work(ctx, "mail", 100*time.Millisecond); return err })
	if err := given("charge", charge, err); err != nil {
		return nil, err
	}
	if err := given("mail", mail, nil); err != nil {
		return nil, err
	}
	if err := workflow.Sleep(ctx, "rest", time.Duration(1+n%8)*time.Second); err != nil {
		return nil, err
	}
	paid, err := workflow.WaitForEvent(ctx, "paid", "order.paid", workflow.Match(n), workflow.Timeout(time.Hour))
	if err != nil {
		return nil, err
	}
	if paid != nil {
		err = paid.Decode(&in)
	}
	if err := given("paid", in.N, err); err != nil {
		return nil, err
	}
	id, err = work(ctx, "ship", 400*time.Millisecond)
	return nil, given("ship", id, err)
})

var nap = workflow.New("nap", func(ctx context.Context, e workflow.Event) (any, error) {
	return nil, workflow.Sleep(ctx, "long", 30*24*time.Hour)
})

func main() {
	end := make(chan os.Signal, 1)
	signal.Notify(end, syscall.SIGTERM) // the first process of a container has to end itself
	go func() { <-end; os.Exit(0) }()
	http.Handle(workflow.Path, workflow.Serve(order, nap))
	http.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "shop") })
	log.Fatal(http.ListenAndServe(":"+os.Getenv("PORT"), nil))
}
