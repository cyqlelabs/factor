package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"time"

	"github.com/cyqlelabs/factor/internal/activity"
)

const activityUsage = `factor activity — what other agents did on this Factor

Who was let in, what each could do, and every request it made: when, with which
tools, at what cost and how it ended. What was asked and answered is not kept.

Usage:
  factor activity                     the last 7 days
  factor activity --since 1h --json   the last hour, a JSON object per line

Flags:
`

// runActivity prints the record of what other agents did here.
func runActivity(args []string, out, errOut io.Writer) error {
	fs := flag.NewFlagSet("activity", flag.ContinueOnError)
	since := fs.Duration("since", 7*24*time.Hour, "how far back to go")
	asJSON := fs.Bool("json", false, "print each entry as JSON, for a log collector")
	fs.SetOutput(errOut)
	fs.Usage = func() {
		fmt.Fprint(errOut, activityUsage)
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	entries, err := activity.Open(activity.Dir(), 0).Since(time.Now().Add(-*since))
	if err != nil {
		return err
	}
	line := json.NewEncoder(out)
	for _, e := range entries {
		if *asJSON {
			err = line.Encode(e)
		} else {
			_, err = fmt.Fprintln(out, e)
		}
		if err != nil {
			return err
		}
	}
	return nil
}
