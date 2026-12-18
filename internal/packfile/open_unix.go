//go:build unix

package packfile

import (
	"os"
	"syscall"
)

func openFile(root *os.Root, name string) (*os.File, error) {
	// A FIFO must not block before the open handle's type can be checked.
	return root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
}
