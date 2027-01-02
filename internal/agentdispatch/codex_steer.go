package agentdispatch

import (
	"encoding/json"
	"fmt"
)

// sendSteer writes one steering prompt. The gate calls it with its lock held.
func (c *codexClient) sendSteer(prompt string) (int, <-chan steerReply, error) {
	params := c.turnParams(prompt)
	params["expectedTurnId"] = c.turnID
	return c.writeSteer(params, c.readSteerAnswer)
}

func (c *codexClient) readSteerAnswer(msg acpJSONRPCMessage) steerReply {
	if msg.Error == nil {
		var accepted struct {
			TurnID string `json:"turnId"`
		}
		if json.Unmarshal(msg.Result, &accepted) == nil && accepted.TurnID == c.turnID {
			return steerReply{Outcome: steerDelivered}
		}
		return steerReply{Outcome: steerUnknown, Error: "codex answered a steering prompt without confirming the active turn"}
	}
	reply := steerReply{Outcome: steerUnknown, Error: fmt.Sprintf("codex answered a steering prompt with RPC error %d", msg.Error.Code)}
	switch msg.Error.Code {
	case acpRPCInvalidRequest: // Codex has no active turn with the expected ID.
		reply.Outcome = steerFinishing
	case acpRPCInvalidParams: // Too long, so a continuation would be refused too.
		reply.Outcome = steerRefused
		reply.Error += steerTooLong
	case acpRPCMethodNotFound:
		reply.Outcome = steerUnavailable
	}
	return reply
}
