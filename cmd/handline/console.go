package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"
)

// sysEnv is what up, down, uninstall and `devices allow` use from the
// system, so that tests can give a fake service manager, a fake
// Tailscale, a terminal of their own and their own paths.
type sysEnv struct {
	in  io.Reader
	tty bool // in and out are a terminal
	// interrupt ends at Ctrl-C.
	interrupt func() (context.Context, context.CancelFunc)
	services  func(home string) (services, error)
	tailscale func(ctx context.Context) tsInfo
	paths     func() (pathFinder, error)
	home      string // the user's home folder
	// poll is how often the device list is looked at while waiting.
	poll time.Duration
	// answerWait bounds the wait for a (re)started serve to answer.
	answerWait time.Duration
	// termWait is how long a term whose job runs is asked again before
	// it counts as not answering.
	termWait time.Duration
	// ide is the installer used to fetch and verify code-server releases.
	ide func() *ideInstaller
}

var newSysEnv = func() *sysEnv {
	home, _ := os.UserHomeDir()
	return &sysEnv{
		in:         os.Stdin,
		tty:        isTerminal(os.Stdin) && isTerminal(os.Stdout),
		interrupt:  signalContext,
		services:   newServices,
		tailscale:  probeTailscale,
		paths:      defaultPathFinder,
		home:       home,
		poll:       time.Second,
		answerWait: 30 * time.Second,
		termWait:   5 * time.Second,
		ide:        newIDEInstaller,
	}
}

// errInterrupted is Ctrl-C while a question was asked.
var errInterrupted = errors.New("interrupted")

// console asks questions on the terminal. Lines are read aside, so that a
// question can be given up at Ctrl-C; whatever was typed before a
// question is not taken as its answer.
type console struct {
	out   io.Writer
	in    io.Reader
	once  sync.Once
	lines chan string
}

func (c *console) start() {
	c.once.Do(func() {
		c.lines = make(chan string, 16)
		go func() {
			br := bufio.NewReader(c.in)
			for {
				line, err := br.ReadString('\n')
				if line != "" || err == nil {
					c.lines <- strings.TrimRight(line, "\r\n")
				}
				if err != nil {
					close(c.lines)
					return
				}
			}
		}()
	})
}

// ask prints prompt and gives the next line typed: io.EOF when input
// ends, errInterrupted when ctx does.
func (c *console) ask(ctx context.Context, prompt string) (string, error) {
	c.start()
	for drained := false; !drained; {
		select {
		case _, ok := <-c.lines:
			if !ok {
				return "", io.EOF
			}
		default:
			drained = true
		}
	}
	fmt.Fprint(c.out, prompt)
	select {
	case line, ok := <-c.lines:
		if !ok {
			fmt.Fprintln(c.out)
			return "", io.EOF
		}
		return strings.TrimSpace(line), nil
	case <-ctx.Done():
		fmt.Fprintln(c.out)
		return "", errInterrupted
	}
}

// yesNo asks until the answer is yes or no; Enter is def.
func (c *console) yesNo(ctx context.Context, prompt string, def bool) (bool, error) {
	for {
		a, err := c.ask(ctx, prompt)
		if err != nil {
			return false, err
		}
		switch strings.ToLower(a) {
		case "":
			return def, nil
		case "y", "yes":
			return true, nil
		case "n", "no":
			return false, nil
		}
		fmt.Fprint(c.out, text.YesOrNo)
	}
}
