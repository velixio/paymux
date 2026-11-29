//go:build !unix

package main

import "os"

func openNoFollow(path string) (*os.File, error) { return os.Open(path) }

func ownedByMe(os.FileInfo) bool { return true }
