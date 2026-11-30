package function

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/OpenViCloud/terraform-provider-openvicloud/api"
	"github.com/OpenViCloud/terraform-provider-openvicloud/wait"
)

// fakeClock moves on when a wait sleeps, so a 10 minute wait takes no time.
func fakeClock() wait.Clock {
	now := time.Unix(0, 0)
	return wait.Clock{Now: func() time.Time { return now }, Sleep: func(d time.Duration) { now = now.Add(d) }}
}

// answering is a function API whose GET of the function answers as the test says.
func answering(t *testing.T, status int, body string) *function {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	client, err := api.New(server.URL, "ovc_token", "test", &http.Client{})
	if err != nil {
		t.Fatal(err)
	}
	return &function{client: client}
}

const databaseDown = `{"status":500,"title":"the database is down","code":"INTERNAL"}`

// Only a 404 says the function is gone. A 5xx or a 401 says nothing about it, and a delete sent on it can hit a function that is still Deploying.
func TestPollDeletable_OnlyA404SkipsTheWait(t *testing.T) {
	cases := map[string]struct {
		status int
		body   string
		done   bool
	}{
		"404 is gone":                {404, `{"status":404,"code":"FUNCTION_NOT_FOUND"}`, true},
		"500 is tried again":         {500, databaseDown, false},
		"401 is tried again":         {401, `{"status":401}`, false},
		"Deploying is waited":        {200, `{"status":"Deploying"}`, false},
		"Active can be deleted":      {200, `{"status":"Active"}`, true},
		"Deleted can be deleted":     {200, `{"status":"Deleted"}`, true},
		"an unknown word is waited":  {200, `{"status":"Mystery"}`, false},
		"no status at all is waited": {200, `{}`, false},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			var last lastAnswer
			done, err := answering(t, c.status, c.body).pollDeletable("fn", &last)(context.Background())
			if err != nil || done != c.done {
				t.Fatalf("done = %v, err = %v; want done = %v", done, err, c.done)
			}
		})
	}
}

// A wait that runs out says what the API last said.
func TestDeleteWait_ThatTimesOut_NamesTheLastAnswer(t *testing.T) {
	r := answering(t, 500, databaseDown)
	var last lastAnswer
	err := wait.Until(context.Background(), fakeClock(), timeout, interval, r.pollDeletable("fn", &last))
	err = last.timeout(err)
	if err == nil || !strings.Contains(err.Error(), "timed out") || !strings.Contains(err.Error(), "the database is down") {
		t.Fatalf("err = %v", err)
	}

	r = answering(t, 200, `{"status":"Deploying"}`)
	last = lastAnswer{}
	err = last.timeout(wait.Until(context.Background(), fakeClock(), timeout, interval, r.pollDeployable("fn", &last)))
	if err == nil || !strings.Contains(err.Error(), "timed out") || !strings.Contains(err.Error(), "the function is Deploying") {
		t.Fatalf("err = %v", err)
	}

	// An error that is not a timeout is left as it is.
	if got := (&lastAnswer{note: "x"}).timeout(context.Canceled); got != context.Canceled {
		t.Fatalf("got %v", got)
	}
}

// A function that is not there ends a deploy wait at once: it will not come back by waiting.
func TestDeployWaits_FailFastOn404(t *testing.T) {
	r := answering(t, 404, `{"status":404,"code":"FUNCTION_NOT_FOUND"}`)
	var last lastAnswer
	var found *api.FunctionQueryResult
	polls := map[string]func(context.Context) (bool, error){
		"before the deploy": r.pollDeployable("fn", &last),
		"after the deploy":  r.pollDeployed("fn", "v1", &found, &last),
	}
	for name, poll := range polls {
		t.Run(name, func(t *testing.T) {
			done, err := poll(context.Background())
			if done || err == nil || !strings.Contains(err.Error(), "does not exist") {
				t.Fatalf("done = %v, err = %v", done, err)
			}
		})
	}
}

// A read that fails is tried again, and its reason is kept for the timeout message.
func TestDeployWaits_ARead500IsTriedAgain(t *testing.T) {
	r := answering(t, 500, databaseDown)
	var last lastAnswer
	var found *api.FunctionQueryResult
	if done, err := r.pollDeployed("fn", "v1", &found, &last)(context.Background()); done || err != nil || !strings.Contains(last.note, "the database is down") {
		t.Fatalf("done = %v, err = %v, last = %q", done, err, last.note)
	}
	last = lastAnswer{}
	if done, err := r.pollGone("fn", &last)(context.Background()); done || err != nil || !strings.Contains(last.note, "the database is down") {
		t.Fatalf("gone: done = %v, err = %v, last = %q", done, err, last.note)
	}
}
