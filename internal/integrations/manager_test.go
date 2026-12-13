package integrations

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"

	"boba/internal/tools"
)

type testIntegration struct {
	id                string
	batch             []tools.Tool
	events            *[]string
	initErr, closeErr error
}

func (i testIntegration) ID() string          { return i.id }
func (i testIntegration) Tools() []tools.Tool { return i.batch }
func (i testIntegration) Initialize() error {
	*i.events = append(*i.events, "start "+i.id)
	return i.initErr
}
func (i testIntegration) Close() error {
	*i.events = append(*i.events, "close "+i.id)
	return i.closeErr
}

type testTool struct{ name, schema string }

func (t testTool) Name() string                                           { return t.name }
func (testTool) Description() string                                      { return "fake integration tool" }
func (t testTool) InputSchema() json.RawMessage                           { return json.RawMessage(t.schema) }
func (testTool) Execute(context.Context, json.RawMessage) (string, error) { return "", nil }

func TestManagerLifecycleAndAtomicRegistration(t *testing.T) {
	const schema = `{"type":"object"}`
	for _, test := range []struct {
		name, otherID, otherName, otherSchema string
		initErr, closeErr                     error
		fail, collision                       bool
	}{
		{name: "success", otherID: "two", otherName: "second", otherSchema: schema},
		{name: "duplicate ID", otherID: "one", otherName: "second", otherSchema: schema, fail: true},
		{name: "duplicate tool", otherID: "two", otherName: "first", otherSchema: schema, fail: true},
		{name: "existing tool collision", otherID: "two", otherName: "existing", otherSchema: schema, fail: true, collision: true},
		{name: "invalid schema", otherID: "two", otherName: "second", otherSchema: "{", fail: true},
		{name: "failed init", otherID: "two", otherName: "second", otherSchema: schema, initErr: errors.New("private cause"), fail: true},
		{name: "failed close", otherID: "two", otherName: "second", otherSchema: schema, closeErr: errors.New("private cause")},
	} {
		t.Run(test.name, func(t *testing.T) {
			registry := tools.NewRegistry()
			if test.collision {
				if err := registry.Register(testTool{"existing", schema}); err != nil {
					t.Fatal(err)
				}
			}
			var events []string
			first := testIntegration{id: "one", batch: []tools.Tool{testTool{"first", schema}}, events: &events}
			second := testIntegration{id: test.otherID, batch: []tools.Tool{testTool{test.otherName, test.otherSchema}}, events: &events, initErr: test.initErr, closeErr: test.closeErr}
			manager, err := Start(registry, first, second)
			if (err != nil) != test.fail {
				t.Fatalf("start: %v", err)
			}
			if _, exists := registry.Get("first"); exists == test.fail {
				t.Fatal("registration was not atomic")
			}
			if test.otherID == "one" {
				if len(events) != 0 {
					t.Fatalf("initialized duplicate IDs: %v", events)
				}
				return
			}
			if !test.fail {
				if err := manager.Close(); (err != nil) != (test.closeErr != nil) {
					t.Fatalf("close: %v", err)
				}
				_ = manager.Close()
			}
			if want := []string{"start one", "start two", "close two", "close one"}; !reflect.DeepEqual(events, want) {
				t.Fatalf("events=%v, want %v", events, want)
			}
		})
	}
}
