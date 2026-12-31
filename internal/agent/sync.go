package agent

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
)

// flush makes files and folders survive a power cut. It covers just these paths: flushing the
// whole machine would wait for every other program's writes too, possibly while the app is down.
func flush(paths []string) error {
	work := make(chan string)
	errs := make(chan error, 16)
	var wg sync.WaitGroup
	for range cap(errs) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var first error
			for p := range work {
				f, err := os.Open(p)
				if err == nil {
					err = errors.Join(f.Sync(), f.Close())
				}
				if first == nil {
					first = err
				}
			}
			errs <- first
		}()
	}
	for _, p := range paths {
		work <- p
	}
	close(work)
	wg.Wait()
	close(errs)
	var all error
	for err := range errs {
		all = errors.Join(all, err)
	}
	return all
}

func flushTree(root string) error {
	var paths []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err == nil && (d.IsDir() || d.Type().IsRegular()) {
			paths = append(paths, p)
		}
		return err
	})
	return errors.Join(err, flush(paths))
}
