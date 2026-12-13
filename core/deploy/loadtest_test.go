package deploy_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestRedeployUnderLoadReal is the zero-dropped-requests exit check against a
// real server, real runtime and real router (the WSL host of docs/21). It
// sends requests in a loop to a deployed service's public URL while it asks
// the server for redeploys, and fails on any error or non-2xx response.
//
//	KILD_LOADTEST_SERVER    http://127.0.0.1:18400 (the kild server)
//	KILD_LOADTEST_TOKEN     kild_pat_… with deploy rights on the project
//	KILD_LOADTEST_RESOURCE  the service's resource id
//	KILD_LOADTEST_URL       the service through the router, e.g. http://web.localhost:18480/
//	KILD_LOADTEST_REDEPLOYS how many redeploys (default 3)
//	KILD_LOADTEST_WORKERS   concurrent clients (default 8)
//
// Skipped when they are unset.
func TestRedeployUnderLoadReal(t *testing.T) {
	server, token, res, target := os.Getenv("KILD_LOADTEST_SERVER"), os.Getenv("KILD_LOADTEST_TOKEN"), os.Getenv("KILD_LOADTEST_RESOURCE"), os.Getenv("KILD_LOADTEST_URL")
	if server == "" || token == "" || res == "" || target == "" {
		t.Skip("set KILD_LOADTEST_SERVER, KILD_LOADTEST_TOKEN, KILD_LOADTEST_RESOURCE and KILD_LOADTEST_URL to run against a real server")
	}
	redeploys, workers := envInt("KILD_LOADTEST_REDEPLOYS", 3), envInt("KILD_LOADTEST_WORKERS", 8)
	api := func(method, path string, out any) {
		t.Helper()
		req, _ := http.NewRequest(method, server+path, bytes.NewReader(nil))
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode >= 300 {
			t.Fatalf("%s %s: %s", method, path, resp.Status)
		}
		if out != nil {
			if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
				t.Fatal(err)
			}
		}
	}
	type dep struct{ ID, State string }
	latest := func() dep {
		var deps []dep
		api(http.MethodGet, "/v1/resources/"+res+"/deployments", &deps)
		if len(deps) == 0 {
			t.Fatal("the resource has no deployment: deploy it once first")
		}
		return deps[0] // newest first
	}

	client := &http.Client{Timeout: 10 * time.Second}
	var sent, failed atomic.Int64
	var mu sync.Mutex
	reasons := map[string]int{}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				sent.Add(1)
				resp, err := client.Get(target)
				why := ""
				switch {
				case err != nil:
					why = err.Error()
				case resp.StatusCode >= 300:
					why = resp.Status
				}
				if resp != nil {
					_ = resp.Body.Close()
				}
				if why != "" {
					failed.Add(1)
					mu.Lock()
					reasons[why]++
					mu.Unlock()
				}
			}
		}()
	}
	for i := range redeploys {
		before := latest()
		api(http.MethodPost, "/v1/resources/"+res+"/redeploy", nil)
		deadline := time.Now().Add(10 * time.Minute)
		for cur := latest(); cur.ID == before.ID || cur.State != "active"; cur = latest() {
			if cur.ID != before.ID && (cur.State == "failed" || cur.State == "crashed" || cur.State == "cancelled") {
				t.Fatalf("redeploy %d ended %s", i+1, cur.State)
			}
			if time.Now().After(deadline) {
				t.Fatalf("redeploy %d still %s after 10 minutes", i+1, cur.State)
			}
			time.Sleep(500 * time.Millisecond)
		}
		time.Sleep(3 * time.Second) // let the old deployment drain under load too
	}
	close(stop)
	wg.Wait()
	if failed.Load() > 0 {
		t.Fatalf("%d of %d requests failed: %v", failed.Load(), sent.Load(), reasons)
	}
	t.Logf("%d requests, 0 failed, across %d redeploys", sent.Load(), redeploys)
}

func envInt(k string, def int) int {
	if n, err := strconv.Atoi(os.Getenv(k)); err == nil && n > 0 {
		return n
	}
	return def
}
