package vhost

import (
	"testing"

	"github.com/ottermq/ottermq/pkg/persistence/implementations/dummy"
)

// No arguments and an empty arguments table are the same declaration: a
// queue created through the management API has an empty table, one declared
// over AMQP (or recovered from disk) can have none (#183).
func TestCreateQueue_RedeclareNilAndEmptyArguments(t *testing.T) {
	tests := []struct {
		name          string
		first, second map[string]any
		wantErr       bool
	}{
		{"nil then empty", nil, map[string]any{}, false},
		{"empty then nil", map[string]any{}, nil, false},
		{"nil then nil", nil, nil, false},
		{"nil then non-empty", nil, map[string]any{"x-max-length": 1}, true},
		{"empty then non-empty", map[string]any{}, map[string]any{"x-max-length": 1}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			vh := NewVhost("/", VHostOptions{QueueBufferSize: 10, Persistence: &dummy.DummyPersistence{}})
			conn := newTestConsumerConnID()
			if _, err := vh.CreateQueue("q", &QueueProperties{Arguments: tt.first}, conn); err != nil {
				t.Fatalf("first CreateQueue: %v", err)
			}
			_, err := vh.CreateQueue("q", &QueueProperties{Arguments: tt.second}, conn)
			if tt.wantErr && err == nil {
				t.Fatal("redeclare with different arguments succeeded, want PRECONDITION_FAILED")
			}
			if !tt.wantErr && err != nil {
				t.Fatalf("redeclare failed: %v", err)
			}
		})
	}
}
