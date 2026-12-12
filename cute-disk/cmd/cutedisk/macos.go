package main

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// readPassword prompts on the terminal with echo off.
func readPassword(prompt string) (string, error) {
	fmt.Fprint(os.Stderr, prompt)
	fd := int(os.Stdin.Fd())
	old, err := unix.IoctlGetTermios(fd, unix.TIOCGETA)
	if err != nil { // not a terminal: read a line (for scripted tests)
		line, err := bufio.NewReader(os.Stdin).ReadString('\n')
		return strings.TrimRight(line, "\r\n"), err
	}
	noEcho := *old
	noEcho.Lflag &^= unix.ECHO
	noEcho.Lflag |= unix.ICANON | unix.ISIG
	if err := unix.IoctlSetTermios(fd, unix.TIOCSETA, &noEcho); err != nil {
		return "", err
	}
	defer func() {
		unix.IoctlSetTermios(fd, unix.TIOCSETA, old)
		fmt.Fprintln(os.Stderr)
	}()
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	return strings.TrimRight(line, "\r\n"), err
}

func launchctl(args ...string) error {
	out, err := exec.Command("/bin/launchctl", args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("launchctl %s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

func guiDomain() string { return "gui/" + strconv.Itoa(os.Getuid()) }

func agentLoaded() bool {
	return exec.Command("/bin/launchctl", "print", guiDomain()+"/"+agentLabel).Run() == nil
}

func startAgent() error {
	if !agentLoaded() {
		return fmt.Errorf("the Cute Disk background service isn't registered: open Cute Disk.app and turn on \"Start Cute Disk at login\"")
	}
	return launchctl("kickstart", guiDomain()+"/"+agentLabel)
}

// stopAgent stops the daemon until next login without unregistering it.
func stopAgent(sock string) error {
	return callControl(sock, "quit", 2*time.Minute, nil)
}
