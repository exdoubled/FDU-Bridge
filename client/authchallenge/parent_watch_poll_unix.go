//go:build unix && !darwin

package authchallenge

func watchProcessExit(pid int, isParent bool, stopCh <-chan struct{}, onExit func()) {
	pollParentExit(pid, isParent, stopCh, onExit)
}
