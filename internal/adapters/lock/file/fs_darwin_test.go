package file

import (
	"syscall"
	"testing"
)

func TestNetworkFS(t *testing.T) {
	tests := []struct {
		name  string
		flags uint32
		want  bool
	}{
		{"local", 0x1000, false},
		{"local with other flags", 0x1000 | 0x1, false},
		{"no flags", 0, true},
		{"other flags only", 0xffffffff &^ 0x1000, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := networkFS(&syscall.Statfs_t{Flags: tt.flags}); got != tt.want {
				t.Errorf("networkFS(%#x) = %t, want %t", tt.flags, got, tt.want)
			}
		})
	}
}
