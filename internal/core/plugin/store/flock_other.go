//go:build !unix && !windows

package store

import "os"

func tryLock(*os.File) (bool, error) { return true, nil }

func unlock(*os.File) error { return nil }

func syncDir(string) {}
