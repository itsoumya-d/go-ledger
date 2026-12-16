package main

import "testing"

// A packet with no state commitment must be rejected, not relayed unverified.
func TestRelayerEngine_RejectsMissingCommitment(t *testing.T) {
	engine := NewRelayerEngine(10, "chain-a", "chain-b")
	packet := &RelayPacket{
		PacketID:      "pkt-empty-proof",
		SourceChain:   "chain-a",
		DestChain:     "chain-b",
		SequenceNonce: 1,
		Payload:       []byte(`{"transfer":{"amount":1}}`),
		GasFee:        10,
	}
	if _, err := engine.VerifyAndRelay(packet); err != ErrInvalidProof {
		t.Fatalf("expected ErrInvalidProof for an empty state_root_hash, got %v", err)
	}
	if got := engine.GetChannelNonce("chain-a", "chain-b"); got != 0 {
		t.Fatalf("channel nonce advanced to %d on a rejected packet", got)
	}
}
