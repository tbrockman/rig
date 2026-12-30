package main

import (
	"log"
	"syscall"
)

// setHostname gives a Linux guest the VM's name, as Incus does.
func setHostname(name string) {
	if err := syscall.Sethostname([]byte(name)); err != nil {
		log.Printf("hostname: %v", err)
	}
}
