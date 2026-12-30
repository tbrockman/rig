package vz

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
)

// A VM's holder runs under launchd, as a job of this user's, rather than as a
// child of the rig that started it. That is what lets it outlive the
// terminal, and what makes it a program of its own to macOS: the Local
// Network prompt and its answer are rig's, not whichever terminal app ran
// `rig start`.

// Label is the launchd job of name's holder.
func Label(name string) string { return "rig.vm." + name }

const plistFile = "launchd.plist"

func xmlEscape(s string) string {
	var b bytes.Buffer
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}

// plist is the job: rig's hidden holder verb for name, run once (KeepAlive
// off: a VM that stopped stays stopped), its output to holder.log, and with
// no throttling, which launchd applies to a job that does not say otherwise.
func plist(label string, argv []string, env map[string]string, log string) []byte {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key><string>` + xmlEscape(label) + `</string>
	<key>ProgramArguments</key>
	<array>
`)
	for _, a := range argv {
		b.WriteString("\t\t<string>" + xmlEscape(a) + "</string>\n")
	}
	b.WriteString("\t</array>\n")
	if len(env) > 0 {
		b.WriteString("\t<key>EnvironmentVariables</key>\n\t<dict>\n")
		keys := make([]string, 0, len(env))
		for k := range env {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			b.WriteString("\t\t<key>" + xmlEscape(k) + "</key><string>" + xmlEscape(env[k]) + "</string>\n")
		}
		b.WriteString("\t</dict>\n")
	}
	b.WriteString(`	<key>StandardOutPath</key><string>` + xmlEscape(log) + `</string>
	<key>StandardErrorPath</key><string>` + xmlEscape(log) + `</string>
	<key>RunAtLoad</key><true/>
	<key>KeepAlive</key><false/>
	<key>ProcessType</key><string>Interactive</string>
</dict>
</plist>
`)
	return []byte(b.String())
}

func launchctl(args ...string) (string, error) {
	out, err := exec.Command("launchctl", args...).CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("launchctl %s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

// domains are where a job of this user's can run: the login session's, and
// the user's own when there is no login session (rig over ssh).
func domains() []string {
	uid := fmt.Sprint(os.Getuid())
	return []string{"gui/" + uid, "user/" + uid}
}

// launch starts name's holder as exe's holder verb. A job left loaded by a
// holder that has exited is taken out first, or launchd refuses the new one.
func (s *Store) launch(name, exe string, args ...string) error {
	dir := s.VMDir(name)
	env := map[string]string{}
	if h := os.Getenv("RIG_HOME"); h != "" {
		env["RIG_HOME"] = h
	}
	p := filepath.Join(dir, plistFile)
	if err := writeAtomic(p, plist(Label(name), append([]string{exe}, args...), env, filepath.Join(dir, HolderLog)), 0o600); err != nil {
		return err
	}
	var errs []string
	for _, d := range domains() {
		_, _ = launchctl("bootout", d+"/"+Label(name))
		if _, err := launchctl("bootstrap", d, p); err != nil {
			errs = append(errs, err.Error())
			continue
		}
		return nil
	}
	return fmt.Errorf("cannot start %s's holder:\n  %s", name, strings.Join(errs, "\n  "))
}

// unload takes name's job out of launchd once its holder has exited, so
// nothing of a stopped VM is left loaded.
func unload(name string) {
	for _, d := range domains() {
		_, _ = launchctl("bootout", d+"/"+Label(name))
	}
}
