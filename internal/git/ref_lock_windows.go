//go:build windows

package git

// tryGateRefLock does nothing on Windows, where no gate's refs are converted
// and so there is nothing to keep apart.
func tryGateRefLock(string, bool) (unlock func(), ok bool, err error) {
	return func() {}, true, nil
}
