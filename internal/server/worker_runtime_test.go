package server

import (
	"testing"

	"github.com/guaidao2/nullbyte/internal/config"
)

func TestWorkerToolSurface(t *testing.T) {
	reg := WorkerTools(config.Default(), nil)
	names := reg.Names()
	want := map[string]bool{
		"shell": true, "read_file": true, "read_image": true, "write_file": true,
		"edit_file": true, "list_dir": true, "grep": true, "http_request": true,
	}
	if len(names) != len(want) {
		t.Fatalf("tools = %v, want exactly the 8 core tools", names)
	}
	for _, name := range names {
		if !want[name] {
			t.Fatalf("unexpected tool %q in %v", name, names)
		}
	}
	for _, banned := range []string{"hint_add", "board_read", "board_write", "skill_list", "knowledge_find", "report_export"} {
		for _, name := range names {
			if name == banned {
				t.Fatalf("legacy tool %q is still exposed", banned)
			}
		}
	}
}
