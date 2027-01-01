package agent

import (
	"github.com/cyqlelabs/factor/internal/provider"
)

// lostTool stands in for a result that was never written down. Nobody knows
// what the call did before the process went away, so that is what it says: read
// as "it did not run", a message that had gone out is sent again.
const lostTool = "No result was recorded for this call: Factor stopped while it was running. " +
	"It may or may not have taken effect, so check before repeating anything that cannot be undone."

// settleCalls puts a history into the one shape every dialect takes: each
// call answered right behind the message that made it, and no result that
// nothing asked for.
//
// A turn writes its calls down before it runs them, so a process that dies in
// between — a power cut, the kernel short of memory — leaves a call that will
// never be answered. OpenAI and Anthropic both refuse a request carrying one,
// and the history is the same on the next try, so that conversation would
// never be answered again.
//
// It works on the copy a request is assembled from. The same history settles
// the same way each time, which is what the prompt cache needs, and offsets
// into the log go on meaning what they meant.
//
// Results are matched by where they stand as well as by id: some models
// number their calls from zero in every reply.
func settleCalls(messages []provider.Message) []provider.Message {
	out := make([]provider.Message, 0, len(messages))
	for i := 0; i < len(messages); {
		m := messages[i]
		i++
		if m.Role == "tool" {
			continue // its call is not in front of it
		}
		out = append(out, m)
		if len(m.ToolCalls) == 0 {
			continue
		}
		var results, others []provider.Message
		for ; i < len(messages) && messages[i].Role != "assistant"; i++ {
			if messages[i].Role == "tool" {
				results = append(results, messages[i])
			} else {
				others = append(others, messages[i])
			}
		}
		for _, call := range m.ToolCalls {
			answer := provider.Message{Role: "tool", ToolCallID: call.ID, Content: lostTool}
			for j, r := range results {
				if r.ToolCallID == call.ID {
					answer = r
					results = append(results[:j], results[j+1:]...)
					break
				}
			}
			out = append(out, answer)
		}
		out = append(out, others...)
	}
	return out
}
