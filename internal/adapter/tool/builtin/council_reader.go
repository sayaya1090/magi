package builtin

// Only these builtins opt in. A plugin registered under the same name does not.
func (Read) CouncilReadOnly()          {}
func (Grep) CouncilReadOnly()          {}
func (Glob) CouncilReadOnly()          {}
func (List) CouncilReadOnly()          {}
func (RecallContext) CouncilReadOnly() {}
