package agentdispatch

import (
	"encoding/json"
	"fmt"
)

const (
	museRPCInputTooLarge = -32002
	museRPCRejected      = -32030
)

type museTurnRequest struct {
	CommandID      string              `json:"commandId"`
	ExpectedTurnID string              `json:"expectedTurnId,omitempty"`
	Input          []map[string]string `json:"input"`
	SessionID      string              `json:"sessionId"`
}

// sendSteer writes one steering prompt. The gate calls it with its lock held.
func (c *museClient) sendSteer(prompt string) (int, <-chan steerReply, error) {
	id, err := newMuseID()
	if err != nil {
		return 0, nil, err
	}
	request := museTurnRequest{SessionID: c.session, CommandID: id, ExpectedTurnID: c.turnID, Input: textInput(prompt)}
	if museInputTooLong(request.Input) {
		answer := make(chan steerReply, 1)
		answer <- steerReply{Outcome: steerRefused, Error: "the prompt is too long for " + museProtocol}
		return 0, answer, nil
	}
	return c.writeSteer(request, func(msg acpJSONRPCMessage) steerReply {
		return c.readSteerAnswer(request, msg)
	})
}

func (c *museClient) readSteerAnswer(request museTurnRequest, msg acpJSONRPCMessage) steerReply {
	if msg.Error == nil {
		var ack museAck
		_ = json.Unmarshal(msg.Result, &ack) // A result it cannot read confirms nothing.
		switch {
		case ack.Status == museAccepted && ack.TurnID == request.ExpectedTurnID:
			c.accepted = append(c.accepted, request)
			return steerReply{Outcome: steerDelivered}
		case ack.Status == "rejected":
			return steerReply{Outcome: steerUnavailable, Error: "muse rejected a steering prompt"}
		}
		return steerReply{Outcome: steerUnknown, Error: "muse answered a steering prompt without confirming the active turn"}
	}
	reply := steerReply{Outcome: steerUnknown, Error: fmt.Sprintf("muse answered a steering prompt with RPC error %d", msg.Error.Code)}
	switch msg.Error.Code {
	case museRPCRejected: // Muse refused the command, so no turn has the prompt.
		reply.Outcome = steerUnavailable
		var rejection struct {
			Reason string `json:"reason"`
		}
		_ = json.Unmarshal(msg.Error.Data, &rejection)
		if rejection.Reason == "already_terminal" || rejection.Reason == "missing_run" {
			reply.Outcome = steerFinishing
		}
	case acpRPCInvalidParams, museRPCInputTooLarge: // A continuation would be refused too.
		reply.Outcome = steerRefused
		reply.Error += steerTooLong
	case acpRPCMethodNotFound:
		reply.Outcome = steerUnavailable
	}
	return reply
}

// unabsorbedInput returns the accepted steering prompts that no turn has read.
func (c *museClient) unabsorbedInput() []map[string]string {
	var input []map[string]string
	for _, request := range c.accepted {
		if !c.absorbed[request.CommandID] {
			input = append(input, request.Input...)
		}
	}
	return input
}
