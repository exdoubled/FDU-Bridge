package core

import (
	"errors"
	"os"
)

const supportsGracefulSignal = false

func terminateProcess(*os.Process) error {
	return nil
}

func killProcess(p *os.Process) error {
	if p == nil {
		return nil
	}
	err := p.Kill()
	if errors.Is(err, os.ErrProcessDone) {
		return nil
	}
	return err
}
