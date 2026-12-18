//go:build !unix

package guardhooks

import "os"

func openPackFile(root *os.Root, name string) (*os.File, error) {
	// Without O_NONBLOCK, reject special files before opening as well as after.
	if err := requireRegularPackFile(root.Stat(name)); err != nil {
		return nil, err
	}
	return root.Open(name)
}
