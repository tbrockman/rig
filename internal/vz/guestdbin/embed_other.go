//go:build !darwin

package guestdbin

import "errors"

func read(string) ([]byte, error) { return nil, errors.New("only a Mac's rig carries rig-guestd") }
