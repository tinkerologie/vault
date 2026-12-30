//go:build !unix

package pbs_test

import "io/fs"

func owner(fs.FileInfo) string { return "" }

func fileID(fs.FileInfo) (id any, links uint64) { return nil, 1 }
