//go:build linux

package upgrade

import "os/exec"

func forceClone(src, dst string) error {
	return exec.Command("/bin/cp", "--reflink=always", "--", src, dst).Run()
}
