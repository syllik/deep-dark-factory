package file

import (
	"syscall"
	"testing"
)

func TestNetworkFS(t *testing.T) {
	tests := []struct {
		name   string
		fsType int64
		want   bool
	}{
		{"nfs", 0x6969, true},
		{"smb", 0x517b, true},
		{"cifs", 0xff534d42, true},
		{"smb2", 0xfe534d42, true},
		{"9p", 0x01021997, true},
		{"afs", 0x5346414f, true},
		{"kafs", 0x6b414653, true},
		{"ceph", 0x00c36400, true},
		{"fuse", 0x65735546, true},
		{"ext4", 0xef53, false},
		{"xfs", 0x58465342, false},
		{"btrfs", 0x9123683e, false},
		{"overlayfs", 0x794c7630, false},
		{"tmpfs", 0x01021994, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := networkFS(&syscall.Statfs_t{Type: tt.fsType}); got != tt.want {
				t.Errorf("networkFS(%#x) = %t, want %t", tt.fsType, got, tt.want)
			}
		})
	}
}
