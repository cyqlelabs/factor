package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/cyqlelabs/factor/internal/activity"
)

func TestActivity(t *testing.T) {
	t.Setenv("FACTOR_HOME", t.TempDir())
	log := activity.Open(activity.Dir(), 30)
	log.Add(activity.Entry{Via: "connections", Event: activity.Approved, Name: "ChatGPT", Access: "may ask"})
	log.Add(activity.Entry{Via: "connections", Event: activity.Request, Name: "ChatGPT", Outcome: activity.Answered, Seconds: 4, Tools: []string{"web_search"}})

	var out, errOut bytes.Buffer
	if err := runActivity(nil, &out, &errOut); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); !strings.Contains(got, "ChatGPT approved: may ask\n") || !strings.Contains(got, "ChatGPT request answered in 4 s, using web_search\n") {
		t.Errorf("it prints %q", got)
	}
	out.Reset()
	if err := runActivity([]string{"--json", "--since", "1h"}, &out, &errOut); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	var last activity.Entry
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &last); err != nil || len(lines) != 2 || last.Event != activity.Request || last.Seconds != 4 {
		t.Errorf("as JSON it prints %q: %v", lines, err)
	}
	if err := runActivity([]string{"-h"}, &out, &errOut); err != nil || !strings.Contains(errOut.String(), "factor activity --since") {
		t.Errorf("-h prints %q: %v", errOut.String(), err)
	}
	if err := runActivity([]string{"--sinse"}, &out, &errOut); err == nil {
		t.Error("an unknown flag is taken")
	}
}
