package amqp

import (
	"bytes"
	"encoding/binary"
	"testing"
)

// An empty arguments table is four zero bytes on the wire, so queue.declare
// has to read it and report an empty table, not leave Arguments nil (#183).
func TestParseQueueDeclareFrame_EmptyArgumentsTable(t *testing.T) {
	var payload bytes.Buffer
	// reserved1
	_ = binary.Write(&payload, binary.BigEndian, uint16(0))
	if err := EncodeShortStr(&payload, "q"); err != nil {
		t.Fatal(err)
	}
	// flags
	payload.WriteByte(0)
	// empty arguments table
	_ = binary.Write(&payload, binary.BigEndian, uint32(0))

	request, err := parseQueueDeclareFrame(payload.Bytes())
	if err != nil {
		t.Fatalf("parseQueueDeclareFrame: %v", err)
	}
	msg, ok := request.Content.(*QueueDeclareMessage)
	if !ok {
		t.Fatalf("content is %T, want *QueueDeclareMessage", request.Content)
	}
	if msg.Arguments == nil {
		t.Fatal("Arguments is nil, want an empty table")
	}
	if len(msg.Arguments) != 0 {
		t.Fatalf("Arguments = %v, want empty", msg.Arguments)
	}
}
