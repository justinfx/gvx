// Eval only, not for upstream: GVX_EVAL_DIRENT_BUF overrides the getdents
// buffer size, to measure its effect on NFS READDIRPLUS use.

package hostfs

import (
	"os"
	"strconv"
)

func init() {
	if n, err := strconv.Atoi(os.Getenv("GVX_EVAL_DIRENT_BUF")); err == nil && n >= 1024 {
		direntBufferSize = n
	}
}
