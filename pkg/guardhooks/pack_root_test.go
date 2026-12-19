package guardhooks

import "os"

// Exercise the second read in isolation for the FIFO and digest mismatch cases.
func loadVerifiedDetectorFile(path string, manifest PackManifest) ([]byte, error) {
	root, err := os.OpenRoot(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	return loadVerifiedDetectorFileAt(root, manifest)
}
