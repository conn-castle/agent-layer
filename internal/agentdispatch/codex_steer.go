package agentdispatch

import (
	"encoding/json"
	"fmt"
	"time"
)

// sendSteer writes one steering prompt. The gate calls it with its lock held.
func (c *codexClient) sendSteer(prompt string) (int, <-chan steerReply, error) {
	params := c.turnParams(prompt)
	params["expectedTurnId"] = c.turnID
	id, written, err := c.sendRequest("turn/steer", params)
	if err != nil {
		return written, nil, err
	}
	answer := make(chan steerReply, 1)
	c.steers[id] = answer
	return written, answer, nil
}

func (c *codexClient) answerSteer(msg acpJSONRPCMessage) {
	var id int64
	if json.Unmarshal(msg.ID, &id) != nil {
		return
	}
	c.steering.mu.Lock()
	answer := c.steers[id]
	delete(c.steers, id)
	c.steering.mu.Unlock()
	if answer == nil {
		return
	}
	// Never log the provider's own text here because it can contain secrets.
	reply := steerReply{Outcome: steerUnknown}
	if msg.Error == nil {
		var accepted struct {
			TurnID string `json:"turnId"`
		}
		if json.Unmarshal(msg.Result, &accepted) == nil && accepted.TurnID == c.turnID {
			answer <- steerReply{Outcome: steerDelivered}
			return
		}
		reply.Error = "codex answered a steering prompt without confirming the active turn"
	} else {
		reply.Error = fmt.Sprintf("codex answered a steering prompt with RPC error %d", msg.Error.Code)
		switch msg.Error.Code {
		case acpRPCInvalidRequest: // Codex has no active turn with the expected ID.
			reply.Outcome = steerFinishing
		case acpRPCInvalidParams: // Too long, so a continuation would be refused too.
			reply.Outcome = steerRefused
			reply.Error += "; the prompt is probably too long"
		case acpRPCMethodNotFound:
			reply.Outcome = steerUnavailable
		}
	}
	appendWorkerLog(c.runDir, "dispatch: "+reply.Error)
	answer <- reply
}

// The gate is closed, so only this reader can change steers. Give Codex
// time to answer prompts racing turn completion before closing stdin.
func (c *codexClient) settleSteers() error {
	deadline := time.After(providerShutdownGrace)
	for len(c.steers) > 0 {
		select {
		case frame, ok := <-c.frames:
			if !ok || frame.err != nil {
				return frame.err
			}
			if frame.msg.Method == "" {
				c.answerSteer(frame.msg)
			}
		case <-deadline:
			return nil // endSteering reports unanswered prompts as unknown.
		}
	}
	return nil
}

func (c *codexClient) endSteering() {
	c.steering.close(true)
	for _, answer := range c.steers {
		answer <- steerReply{Outcome: steerUnknown, Error: "the turn ended before Codex answered the steering prompt"}
	}
}
