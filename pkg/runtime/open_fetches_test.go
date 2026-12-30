package runtime

import "testing"

// A runtime's CancelOpenFetches reaches the ones below it, not the one above, and forgets
// one that has been disposed.
func TestCancelOpenFetches_ReachesChildren(t *testing.T) {
	var calls []string
	start := func(name string, open int, parent *Runtime) *Runtime {
		t.Helper()
		rt, err := New(DefaultConfig())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(rt.Dispose)
		rt.OnCancelOpenFetches(func() int { calls = append(calls, name); return open })
		if parent != nil {
			rt.ShareOpenFetches(parent)
		}
		return rt
	}
	root := start("root", 1, nil)
	child := start("child", 10, root)
	grandchild := start("grandchild", 100, child)

	if n := root.CancelOpenFetches(); n != 111 {
		t.Errorf("root cancelled %d, want 111", n)
	}
	if n := child.CancelOpenFetches(); n != 110 {
		t.Errorf("child cancelled %d, want 110", n)
	}
	grandchild.Dispose()
	child.Dispose()
	calls = nil
	if n := root.CancelOpenFetches(); n != 1 || len(calls) != 1 {
		t.Errorf("root cancelled %d through %v after its children ended, want 1", n, calls)
	}
}
