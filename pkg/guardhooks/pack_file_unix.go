//go:build unix

package guardhooks

import (
	"os"
	"syscall"
)

func openPackFile(root *os.Root, name string) (*os.File, error) {
	// A FIFO must not wait for a writer before the handle can be checked.
	return root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
}
