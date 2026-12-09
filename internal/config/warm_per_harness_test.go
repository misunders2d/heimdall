package config

import "testing"

// harness.max_warm_per_harness: known harness keys, values >= 0.
func TestMaxWarmPerHarness(t *testing.T) {
	base := `"data_dir":"/tmp/h","mode":"corporate","owners":["t:1"],"run_as":{"owner":{"user":"root"},"employee":{"user":"worker"}}`
	for _, caps := range []string{`{"agy":2}`, `{"agy":0,"codex":3}`} {
		c, err := Parse([]byte(`{` + base + `,"harness":{"max_warm_per_harness":` + caps + `}}`))
		if err != nil {
			t.Errorf("%s rejected: %v", caps, err)
		} else if len(c.Harness.MaxWarmPerHarness) == 0 {
			t.Errorf("%s not read", caps)
		}
	}
	for _, caps := range []string{`{"vim":1}`, `{"agy":-1}`} {
		if _, err := Parse([]byte(`{` + base + `,"harness":{"max_warm_per_harness":` + caps + `}}`)); err == nil {
			t.Errorf("%s accepted", caps)
		}
	}
}
