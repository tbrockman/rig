package guestdbin

import "embed"

//go:embed bin
var bins embed.FS

func read(name string) ([]byte, error) { return bins.ReadFile("bin/" + name) }
