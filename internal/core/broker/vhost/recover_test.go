package vhost

import (
	"net"
	"testing"
	"time"

	"github.com/ottermq/ottermq/internal/core/amqp"
	"github.com/ottermq/ottermq/internal/testutil"
)

// mockFrameSender implements FrameSender for testing
type mockFrameSender struct {
	sentFrames []sentFrame
	sendError  error
}

type sentFrame struct {
	connID  ConnectionID
	channel uint16
	frame   []byte
}

func (m *mockFrameSender) SendFrame(connID ConnectionID, channel uint16, frame []byte) error {
	if m.sendError != nil {
		return m.sendError
	}
	m.sentFrames = append(m.sentFrames, sentFrame{
		connID:  connID,
		channel: channel,
		frame:   frame,
	})
	return nil
}

func (*mockFrameSender) ConsumerCancelNotify(ConnectionID) bool { return false }

func TestHandleBasicRecover_RequeueTrue(t *testing.T) {
	vh := setupTestVHost()
	connID := newTestConsumerConnID()

	// Create queue
	q, err := vh.CreateQueue("q1", nil, connID)
	if err != nil {
		t.Fatalf("CreateQueue failed: %v", err)
	}

	// Setup channel delivery state with unacked messages
	key := ConnectionChannelKey{connID, 1}
	ch := &ChannelDeliveryState{
		UnackedByTag:      make(map[uint64]*DeliveryRecord),
		UnackedByConsumer: make(map[string]map[uint64]*DeliveryRecord),
	}
	vh.mu.Lock()
	vh.ChannelDeliveries[key] = ch
	vh.mu.Unlock()

	// Add unacked messages
	m1 := Message{ID: "msg1", Body: []byte("test1")}
	m2 := Message{ID: "msg2", Body: []byte("test2")}

	ch.mu.Lock()
	record := &DeliveryRecord{
		DeliveryTag: 1,
		ConsumerTag: "ctag1",
		QueueName:   "q1",
		Message:     m1,
	}
	ch.UnackedByTag[1] = record
	if ch.UnackedByConsumer["ctag1"] == nil {
		ch.UnackedByConsumer["ctag1"] = make(map[uint64]*DeliveryRecord)
	}
	ch.UnackedByConsumer["ctag1"][1] = record

	record2 := &DeliveryRecord{
		DeliveryTag: 2,
		ConsumerTag: "ctag1",
		QueueName:   "q1",
		Message:     m2,
	}
	ch.UnackedByTag[2] = record2
	if ch.UnackedByConsumer["ctag1"] == nil {
		ch.UnackedByConsumer["ctag1"] = make(map[uint64]*DeliveryRecord)
	}
	ch.UnackedByConsumer["ctag1"][2] = record2
	ch.mu.Unlock()

	// Call recover with requeue=true
	if err := vh.HandleBasicRecover(connID, 1, true); err != nil {
		t.Fatalf("HandleBasicRecover failed: %v", err)
	}

	// Verify unacked is cleared
	ch.mu.Lock()
	unackedCount := len(ch.UnackedByTag)
	ch.mu.Unlock()
	if unackedCount != 0 {
		t.Errorf("expected 0 unacked after recover, got %d", unackedCount)
	}

	// Verify messages requeued
	if q.Len() != 2 {
		t.Errorf("expected 2 messages in queue, got %d", q.Len())
	}

	// Verify messages marked as redelivered
	if !vh.ShouldRedeliver("msg1") {
		t.Error("msg1 should be marked for redelivery")
	}
	if !vh.ShouldRedeliver("msg2") {
		t.Error("msg2 should be marked for redelivery")
	}
}

func TestHandleBasicRecover_RequeueFalse_ConsumerExists(t *testing.T) {
	vh := setupTestVHost()
	connID := newTestConsumerConnID()

	// Create queue
	if _, err := vh.CreateQueue("q1", nil, connID); err != nil {
		t.Fatalf("CreateQueue failed: %v", err)
	}

	// Register consumer
	consumer := &Consumer{
		Tag:          "ctag1",
		Channel:      1,
		QueueName:    "q1",
		ConnectionID: connID,
		Props:        &ConsumerProperties{NoAck: false},
	}
	consumer.Active.Store(true)

	consumerKey := ConsumerKey{Channel: 1, Tag: "ctag1"}
	vh.mu.Lock()
	vh.Consumers[consumerKey] = consumer
	channelKey := ConnectionChannelKey{connID, 1}
	vh.ConsumersByChannel[channelKey] = []*Consumer{consumer}
	vh.mu.Unlock()

	// Setup mock framer that always succeeds
	vh.framer = &testutil.MockFramer{}

	// Setup mock frame sender
	mockSender := &mockFrameSender{}
	vh.SetFrameSender(mockSender)

	// Setup channel delivery state with unacked message
	ch := &ChannelDeliveryState{
		UnackedByTag:      make(map[uint64]*DeliveryRecord),
		UnackedByConsumer: make(map[string]map[uint64]*DeliveryRecord),
	}
	vh.mu.Lock()
	vh.ChannelDeliveries[channelKey] = ch
	vh.mu.Unlock()

	m1 := Message{ID: "msg1", Body: []byte("test1")}
	ch.mu.Lock()
	ch.LastDeliveryTag = 1 // Set counter so next delivery gets tag 2
	ch.UnackedByTag[1] = &DeliveryRecord{
		DeliveryTag: 1,
		ConsumerTag: "ctag1",
		QueueName:   "q1",
		Message:     m1,
	}
	if ch.UnackedByConsumer["ctag1"] == nil {
		ch.UnackedByConsumer["ctag1"] = make(map[uint64]*DeliveryRecord)
	}
	ch.UnackedByConsumer["ctag1"][1] = ch.UnackedByTag[1]
	ch.mu.Unlock()

	// Call recover with requeue=false
	if err := vh.HandleBasicRecover(connID, 1, false); err != nil {
		t.Fatalf("HandleBasicRecover failed: %v", err)
	}

	// Verify new delivery was created with new tag (old tag 1 was cleared, new tag assigned)
	ch.mu.Lock()
	_, oldExists := ch.UnackedByTag[1]
	newUnackedCount := len(ch.UnackedByTag)
	var newTag uint64
	for tag := range ch.UnackedByTag {
		newTag = tag
		break
	}
	ch.mu.Unlock()

	if oldExists {
		t.Error("old delivery tag 1 should be cleared")
	}
	if newUnackedCount != 1 {
		t.Errorf("expected 1 new unacked after redelivery, got %d", newUnackedCount)
	}
	if newTag != 2 {
		t.Errorf("expected new delivery tag 2 (ch.LastDeliveryTag incremented from 1), got %d", newTag)
	}
}

func TestHandleBasicRecover_RequeueFalse_ConsumerGone(t *testing.T) {
	vh := setupTestVHost()
	connID := newTestConsumerConnID()

	// Create queue
	q, err := vh.CreateQueue("q1", nil, connID)
	if err != nil {
		t.Fatalf("CreateQueue failed: %v", err)
	}

	// Setup channel delivery state with unacked message, but NO consumer
	key := ConnectionChannelKey{connID, 1}
	ch := &ChannelDeliveryState{
		UnackedByTag:      make(map[uint64]*DeliveryRecord),
		UnackedByConsumer: make(map[string]map[uint64]*DeliveryRecord),
	}
	vh.mu.Lock()
	vh.ChannelDeliveries[key] = ch
	vh.mu.Unlock()

	m1 := Message{ID: "msg1", Body: []byte("test1")}
	ch.mu.Lock()
	ch.UnackedByTag[1] = &DeliveryRecord{
		DeliveryTag: 1,
		ConsumerTag: "ctag-missing",
		QueueName:   "q1",
		Message:     m1,
	}
	if ch.UnackedByConsumer["ctag-missing"] == nil {
		ch.UnackedByConsumer["ctag-missing"] = make(map[uint64]*DeliveryRecord)
	}
	ch.UnackedByConsumer["ctag-missing"][1] = ch.UnackedByTag[1]
	ch.mu.Unlock()

	// Call recover with requeue=false
	if err := vh.HandleBasicRecover(connID, 1, false); err != nil {
		t.Fatalf("HandleBasicRecover failed: %v", err)
	}

	// Verify unacked is cleared
	ch.mu.Lock()
	unackedCount := len(ch.UnackedByTag)
	ch.mu.Unlock()
	if unackedCount != 0 {
		t.Errorf("expected 0 unacked after recover, got %d", unackedCount)
	}

	// Verify message requeued (fallback when consumer is gone)
	if q.Len() != 1 {
		t.Errorf("expected 1 message requeued, got %d", q.Len())
	}

	// Verify message marked as redelivered
	if !vh.ShouldRedeliver("msg1") {
		t.Error("msg1 should be marked for redelivery")
	}
}

func TestHandleBasicRecover_RequeueFalse_DeliveryFails(t *testing.T) {
	vh := setupTestVHost()
	connID := newTestConsumerConnID()

	// Create queue
	q, err := vh.CreateQueue("q1", nil, connID)
	if err != nil {
		t.Fatalf("CreateQueue failed: %v", err)
	}

	// Register consumer
	consumer := &Consumer{
		Tag:          "ctag1",
		Channel:      1,
		QueueName:    "q1",
		ConnectionID: connID,
		Props:        &ConsumerProperties{NoAck: false},
	}
	consumer.Active.Store(true)

	consumerKey := ConsumerKey{Channel: 1, Tag: "ctag1"}
	vh.mu.Lock()
	vh.Consumers[consumerKey] = consumer
	channelKey := ConnectionChannelKey{connID, 1}
	vh.ConsumersByChannel[channelKey] = []*Consumer{consumer}
	vh.mu.Unlock()

	// Setup mock framer that FAILS
	vh.framer = &testutil.MockFramer{SendError: &net.OpError{Op: "write", Err: net.ErrClosed}}

	// Setup mock frame sender that FAILS
	mockSender := &mockFrameSender{sendError: &net.OpError{Op: "write", Err: net.ErrClosed}}
	vh.SetFrameSender(mockSender)

	// Setup channel delivery state with unacked message
	ch := &ChannelDeliveryState{
		UnackedByTag:      make(map[uint64]*DeliveryRecord),
		UnackedByConsumer: make(map[string]map[uint64]*DeliveryRecord),
	}
	vh.mu.Lock()
	vh.ChannelDeliveries[channelKey] = ch
	vh.mu.Unlock()

	m1 := Message{ID: "msg1", Body: []byte("test1")}
	ch.mu.Lock()
	ch.UnackedByTag[1] = &DeliveryRecord{
		DeliveryTag: 1,
		ConsumerTag: "ctag1",
		QueueName:   "q1",
		Message:     m1,
	}
	if ch.UnackedByConsumer["ctag1"] == nil {
		ch.UnackedByConsumer["ctag1"] = make(map[uint64]*DeliveryRecord)
	}
	ch.UnackedByConsumer["ctag1"][1] = ch.UnackedByTag[1]

	ch.mu.Unlock()

	// Call recover with requeue=false
	if err := vh.HandleBasicRecover(connID, 1, false); err != nil {
		t.Fatalf("HandleBasicRecover failed: %v", err)
	}

	// Verify old unacked is cleared
	ch.mu.Lock()
	unackedCount := len(ch.UnackedByTag)
	ch.mu.Unlock()
	if unackedCount != 0 {
		t.Errorf("expected 0 unacked after failed redelivery, got %d", unackedCount)
	}

	// Verify message requeued (fallback on delivery failure)
	if q.Len() != 1 {
		t.Errorf("expected 1 message requeued after failed delivery, got %d", q.Len())
	}

	// Verify message marked as redelivered
	if !vh.ShouldRedeliver("msg1") {
		t.Error("msg1 should be marked for redelivery after failed delivery")
	}
}

func TestHandleBasicRecover_NoChannelState(t *testing.T) {
	vh := setupTestVHost()
	connID := newTestConsumerConnID()

	// Call recover without setting up channel state
	err := vh.HandleBasicRecover(connID, 1, true)
	if err == nil {
		t.Error("expected error when channel state missing, got nil")
	}
}

func TestRedeliveredMarkLifecycle(t *testing.T) {
	var options = VHostOptions{
		QueueBufferSize: 1000,
		Persistence:     nil,
	}
	vh := NewVhost("test-vhost", options)

	// Mark a message as redelivered
	vh.markAsRedelivered("msg1")

	// Verify it's marked
	if !vh.ShouldRedeliver("msg1") {
		t.Error("msg1 should be marked for redelivery")
	}

	// Clear the mark
	vh.clearRedeliveredMark("msg1")

	// Verify it's cleared
	if vh.ShouldRedeliver("msg1") {
		t.Error("msg1 should not be marked after clearing")
	}
}

func TestHandleBasicRecover_RequeueFalse_BasicGet(t *testing.T) {
	vh := setupTestVHost()
	connID := newTestConsumerConnID()

	// Create queue
	q, err := vh.CreateQueue("q1", nil, connID)
	if err != nil {
		t.Fatalf("CreateQueue failed: %v", err)
	}

	// Setup channel delivery state with a Basic.Get unacked message
	key := ConnectionChannelKey{connID, 1}
	ch := &ChannelDeliveryState{
		UnackedByTag:      make(map[uint64]*DeliveryRecord),
		UnackedByConsumer: make(map[string]map[uint64]*DeliveryRecord),
		UnackedByGet:      make(map[uint64]*DeliveryRecord),
	}
	vh.mu.Lock()
	vh.ChannelDeliveries[key] = ch
	vh.mu.Unlock()

	m1 := Message{ID: "msg1", Body: []byte("test1")}
	ch.mu.Lock()
	record := &DeliveryRecord{
		DeliveryTag: 1,
		FromGet:     true,
		QueueName:   "q1",
		Message:     m1,
	}
	ch.UnackedByTag[1] = record
	ch.UnackedByGet[1] = record
	ch.mu.Unlock()

	// Call recover with requeue=false
	// Since a Basic.Get delivery has no consumer, it should requeue the message
	if err := vh.HandleBasicRecover(connID, 1, false); err != nil {
		t.Fatalf("HandleBasicRecover failed: %v", err)
	}

	// Verify unacked is cleared
	ch.mu.Lock()
	unackedCount := len(ch.UnackedByTag)
	getUnacked := len(ch.UnackedByGet)
	ch.mu.Unlock()
	if unackedCount != 0 {
		t.Errorf("expected 0 unacked after recover, got %d", unackedCount)
	}
	if getUnacked != 0 {
		t.Errorf("expected 0 basic.get unacked after recover, got %d", getUnacked)
	}

	// Verify message was requeued (not redelivered, since Basic.Get has no consumer)
	if q.Len() != 1 {
		t.Errorf("expected 1 message requeued (Basic.Get has no consumer), got %d", q.Len())
	}

	// Verify message marked as redelivered
	if !vh.ShouldRedeliver("msg1") {
		t.Error("msg1 should be marked for redelivery")
	}
}

func TestRequeueMessage_TTLExpiration(t *testing.T) {
	tests := []struct {
		name            string
		queueTTL        int64
		age             time.Duration
		withDLX         bool
		wantSourceLen   int
		wantDLQLen      int
		wantRedelivered bool
	}{
		{
			name:            "expired message with DLX is dead-lettered and not requeued",
			queueTTL:        100,
			age:             -time.Hour,
			withDLX:         true,
			wantSourceLen:   0,
			wantDLQLen:      1,
			wantRedelivered: false,
		},
		{
			name:            "expired message without DLX is discarded and not requeued",
			queueTTL:        100,
			age:             -time.Hour,
			withDLX:         false,
			wantSourceLen:   0,
			wantDLQLen:      0,
			wantRedelivered: false,
		},
		{
			name:            "unexpired message is requeued",
			queueTTL:        60000,
			age:             -time.Millisecond,
			withDLX:         true,
			wantSourceLen:   1,
			wantDLQLen:      0,
			wantRedelivered: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			vh := setupTestVHost()
			vh.ActiveExtensions["ttl"] = true
			vh.TTLManager = &DefaultTTLManager{vh: vh}
			connID := newTestConsumerConnID()

			if tt.withDLX {
				if err := vh.CreateExchange("dlx", "direct", nil); err != nil {
					t.Fatalf("CreateExchange failed: %v", err)
				}
				if _, err := vh.CreateQueue("dlq", nil, connID); err != nil {
					t.Fatalf("CreateQueue dlq failed: %v", err)
				}
				if err := vh.BindQueue("dlx", "dlq", "dead", nil, connID); err != nil {
					t.Fatalf("BindQueue failed: %v", err)
				}
			}

			props := NewQueueProperties()
			props.Arguments = map[string]any{
				"x-message-ttl": tt.queueTTL,
			}
			if tt.withDLX {
				props.Arguments["x-dead-letter-exchange"] = "dlx"
				props.Arguments["x-dead-letter-routing-key"] = "dead"
			}
			q, err := vh.CreateQueue("q1", props, connID)
			if err != nil {
				t.Fatalf("CreateQueue failed: %v", err)
			}

			msg := Message{
				ID:         "msg1",
				Body:       []byte("test"),
				EnqueuedAt: time.Now().Add(tt.age),
				Properties: amqp.BasicProperties{
					Headers: make(map[string]any),
				},
			}
			vh.requeueMessage(&DeliveryRecord{
				DeliveryTag: 1,
				QueueName:   "q1",
				Message:     msg,
			})

			dlqLen := 0
			if tt.withDLX {
				dlqLen = vh.Queues["dlq"].Len()
			}
			if got := q.Len(); got != tt.wantSourceLen {
				t.Errorf("source queue length = %d, want %d", got, tt.wantSourceLen)
			}
			if dlqLen != tt.wantDLQLen {
				t.Errorf("dead-letter queue length = %d, want %d", dlqLen, tt.wantDLQLen)
			}
			if got := vh.ShouldRedeliver(msg.ID); got != tt.wantRedelivered {
				t.Errorf("redelivered mark = %v, want %v", got, tt.wantRedelivered)
			}
		})
	}
}
