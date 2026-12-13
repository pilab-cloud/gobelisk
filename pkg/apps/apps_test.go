package apps

import "testing"

func TestRegistryRegisterAndInvoke(t *testing.T) {
	reg := NewRegistry()
	called := ""
	reg.Register(FuncHandler{
		AppName: "echo",
		Desc:    "Echo test app",
		Fn: func(ctx Context) error {
			called = ctx.CallID + ":" + ctx.Caller
			return nil
		},
	})
	if got := reg.List(); len(got) != 1 || got[0] != "echo" {
		t.Fatalf("List = %v, want [echo]", got)
	}
	if err := reg.Invoke("echo", Context{CallID: "c1", Caller: "100"}); err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	if called != "c1:100" {
		t.Fatalf("called = %q, want c1:100", called)
	}
	if err := reg.Invoke("missing", Context{}); err == nil {
		t.Fatal("expected error invoking missing app")
	}
}
