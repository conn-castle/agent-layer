package agentdispatch

import (
	"encoding/json"
	"fmt"

	"github.com/conn-castle/agent-layer/internal/dispatchcontract"
)

const (
	museCommandIDKey     = "commandId"
	museRPCInputTooLarge = -32002
	museRPCRejected      = -32030
)

// sendSteer writes one steering prompt. The gate calls it with its lock held.
func (c *museClient) sendSteer(prompt string) (int, <-chan steerReply, error) {
	commandID, err := dispatchcontract.NewUUIDv7()
	if err != nil {
		return 0, nil, err
	}
	request := map[string]any{
		jsonSessionIDCamelKey: c.session, museCommandIDKey: commandID, rpcExpectedTurn: c.turnID,
		rpcInputKey: []map[string]string{museInput(prompt)},
	}
	if museRequestTooLong(request) {
		answer := make(chan steerReply, 1)
		answer <- steerReply{Outcome: steerRefused, Error: "the prompt is too long for " + museProtocol}
		return 0, answer, nil
	}
	return c.writeSteer(request)
}

func (c *museClient) readSteerAnswer(request map[string]any, msg acpJSONRPCMessage) steerReply {
	if msg.Error == nil {
		var ack museAck
		if json.Unmarshal(msg.Result, &ack) == nil && ack.Status == museAccepted && ack.TurnID == request[rpcExpectedTurn] {
			c.accepted = append(c.accepted, request)
			return steerReply{Outcome: steerDelivered}
		}
		return steerReply{Outcome: steerUnknown, Error: "muse answered a steering prompt without confirming the active turn"}
	}
	reply := steerReply{Outcome: steerUnknown, Error: fmt.Sprintf("muse answered a steering prompt with RPC error %d", msg.Error.Code)}
	switch msg.Error.Code {
	case museRPCRejected:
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
		id, _ := request[museCommandIDKey].(string)
		if _, read := c.absorbed[id]; !read {
			input = append(input, request[rpcInputKey].([]map[string]string)...)
		}
	}
	return input
}
