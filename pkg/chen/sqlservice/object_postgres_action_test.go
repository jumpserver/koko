package sqlservice

import "testing"

func TestPostgresTriggerRenameCapability(t *testing.T) {
	actions := []string{"inspect", "definition", "rename", "drop", "setState"}
	if !pgObjectActionAllowed(actions, "rename") || pgObjectActionAllowed(actions, "edit") {
		t.Fatal("renaming a trigger must not require or grant source editing")
	}
	if pgObjectActionAllowed([]string{"edit"}, "rename") {
		t.Fatal("rename requires the explicit rename capability")
	}
}
