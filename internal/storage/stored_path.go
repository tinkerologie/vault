package storage

import "strings"

// StoredPath returns the form in which a Destination of destType tells paths
// apart. S3 replaces characters in each segment and SMB ignores case, so two
// names that differ here can be one folder there.
func StoredPath(destType, p string) string {
	switch destType {
	case "s3":
		segments := strings.Split(p, "/")
		for i, s := range segments {
			segments[i] = SanitizeKeySegment(s)
		}
		return strings.Join(segments, "/")
	case "smb":
		return strings.ToLower(p)
	default:
		return p
	}
}
