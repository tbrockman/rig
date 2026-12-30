package main

import (
	"log"
	"os/exec"
	"strings"
)

// setHostname gives a macOS guest the VM's name, under each of the three
// names macOS keeps. rig's image has no user who could have chosen others.
func setHostname(name string) {
	for _, key := range []string{"ComputerName", "LocalHostName", "HostName"} {
		cur, _ := exec.Command("/usr/sbin/scutil", "--get", key).Output()
		if strings.TrimSpace(string(cur)) == name {
			continue
		}
		if out, err := exec.Command("/usr/sbin/scutil", "--set", key, name).CombinedOutput(); err != nil {
			log.Printf("hostname: scutil --set %s: %v: %s", key, err, strings.TrimSpace(string(out)))
		}
	}
}
