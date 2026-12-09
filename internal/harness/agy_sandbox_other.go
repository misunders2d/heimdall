//go:build !linux

package harness

import "errors"

// AgySandbox needs Linux Landlock: elsewhere employee AGY never starts.
func AgySandbox(argv []string) error {
	return errors.New("agy-sandbox: Linux Landlock is required; refusing to run agy unconfined")
}
