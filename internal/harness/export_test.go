package harness

// SetSharedAgentsPath points employee Claude at a test AGENTS.md; the
// returned function restores the canonical path.
func SetSharedAgentsPath(p string) func() {
	old := sharedAgentsPath
	sharedAgentsPath = p
	return func() { sharedAgentsPath = old }
}
