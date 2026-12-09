package harness

import (
	"slices"
	"testing"
)

// AGY runs `agy acp` (AgentNet 28fe4fc8 agyacp.go): no stream-json, no -p,
// no --mode (agy acp ignores it, Contabo 1.5.27). The permission bypass is
// never in the shared launch, so an employee launch cannot inherit it.
func TestAgyLaunchIsACP(t *testing.T) {
	args := defs["agy"].args
	if !slices.Equal(args, []string{"acp"}) || !defs["agy"].steer {
		t.Fatalf("agy launch %q steer=%t", args, defs["agy"].steer)
	}
	if a, err := sessionArgs("agy", Session{ID: "c0ffee00-0000-4000-8000-000000000000", Resume: true}, t.TempDir()); err != nil || len(a) != 0 {
		t.Fatalf("agy session args %q %v", a, err)
	}
	// Employee AGY (PR2) adds its controls in employeeArgs and its lease,
	// never in the shared launch.
	if !EmployeeCapable("agy") {
		t.Fatal("employee agy not capable")
	}
}

func TestWarmConfigPerHarness(t *testing.T) {
	c := WarmConfig{}.defaults()
	if c.harnessCap("agy") != 2 || c.harnessCap("claude") != -1 {
		t.Fatalf("defaults %v", c.MaxWarmPerHarness)
	}
	user := map[string]int{"codex": 3}
	c = WarmConfig{MaxWarmPerHarness: user}.defaults()
	if c.harnessCap("agy") != 2 || c.harnessCap("codex") != 3 {
		t.Fatalf("merge %v", c.MaxWarmPerHarness)
	}
	c.MaxWarmPerHarness["codex"] = 9
	if user["codex"] != 3 {
		t.Fatal("defaults changed the caller's map")
	}
	if c := (WarmConfig{MaxWarmPerHarness: map[string]int{"agy": 0}}).defaults(); c.harnessCap("agy") != 0 {
		t.Fatal("explicit 0 overridden")
	}
	for _, bad := range []map[string]int{{"vim": 1}, {"agy": -1}} {
		if (WarmConfig{MaxWarmPerHarness: bad}).Validate() == nil {
			t.Errorf("%v accepted", bad)
		}
	}
	if (WarmConfig{MaxWarmPerHarness: map[string]int{"agy": 0, "pi": 4}}).Validate() != nil {
		t.Fatal("valid caps refused")
	}
}
