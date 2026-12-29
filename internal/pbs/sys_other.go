//go:build !unix

package pbs

import (
	"io/fs"
	"os"
	"time"
)

// These platforms have no Unix owners, and hard links are stored as files.

type inode struct{}

func unixStat(fs.FileInfo) (uid, gid uint32, id inode, links uint64) { return 0, 0, inode{}, 0 }

func canChown() bool { return false }

func setLinkTime(*os.Root, string, time.Time) error { return nil }
