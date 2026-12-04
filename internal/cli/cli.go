package cli

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"os/signal"
	"sort"
	"syscall"
	"time"

	"github.com/soulteary/hello/internal/animation"
	"github.com/soulteary/hello/internal/render"
)

// UsageExamples is the example block appended to the flag usage output.
const UsageExamples = `
Examples:
  hello                      # play the default parrot animation
  hello pedro                # play the pedro animation (positional arg)
  hello -a cat               # play the cat animation (named flag)
  hello -animation coffee    # long form of -a
  hello -list                # list all available animations
  hello -mono -delay 120     # disable rainbow, slower frames
  hello -loops 3 pedro       # play pedro for 3 loops then exit
  hello -once                # print one plain frame and exit (smoke test)
  hello -listen :8080        # serve HTTP instead of playing an animation
  hello -listen :8080 -a cat # serve cat to curl and browsers
`

// defaultAnimation is played when no animation is requested.
const defaultAnimation = "parrot"

// MaxFrameDelay protects callers of Run from accidentally creating a ticker
// that appears frozen for minutes. The command-line and HTTP entry points use
// the same upper bound.
const MaxFrameDelay = 60 * time.Second

// Options bundles the resolved runtime configuration for Run. main parses
// command-line flags; Run validates programmatic callers before wiring up the
// inventory, renderer and loop.
type Options struct {
	Animation string
	Loops     int
	Delay     time.Duration
	Mono      bool
	List      bool
	// Once prints the first frame as plain text, without ANSI control
	// sequences, and exits. It is intended for smoke tests such as
	// `docker run --rm soulteary/hello -once`.
	Once bool

	Stdout io.Writer
	Stderr io.Writer
}

// Run executes the CLI with the given options and returns a process exit
// code. It never calls os.Exit so that it stays testable; main translates
// the returned code into os.Exit.
func Run(opts Options) int {
	return run(opts, animation.NewInventory())
}

func run(opts Options, inventory animation.Inventory) int {
	if opts.Stdout == nil {
		opts.Stdout = os.Stdout
	}
	if opts.Stderr == nil {
		opts.Stderr = os.Stderr
	}
	if opts.Delay <= 0 {
		fmt.Fprintln(opts.Stderr, "delay must be > 0")
		return 2
	}
	if opts.Delay > MaxFrameDelay {
		fmt.Fprintf(opts.Stderr, "delay must be <= %d ms\n", MaxFrameDelay/time.Millisecond)
		return 2
	}
	if opts.Loops < 0 {
		fmt.Fprintln(opts.Stderr, "loops must be >= 0")
		return 2
	}

	if opts.List {
		return listAnimations(opts, inventory)
	}

	name := pickAnimationName(opts.Animation, nil, defaultAnimation)
	anim, ok := inventory[name]
	if !ok {
		fmt.Fprintf(opts.Stderr, "Animation %q not found. Available: %v\n",
			name, availableAnimations(inventory))
		return 1
	}

	if opts.Once {
		if err := writeFirstFrame(opts.Stdout, anim); err != nil {
			fmt.Fprintf(opts.Stderr, "write output: %v\n", err)
			return 1
		}
		return 0
	}

	renderer := render.NewRenderer(opts.Stdout, opts.Mono)
	stop, cleanup := installSignalHandler()
	defer cleanup()

	if err := renderer.Begin(); err != nil {
		fmt.Fprintf(opts.Stderr, "write output: %v\n", err)
		return 1
	}

	runErr := runLoop(renderer, anim, loopOptions{
		loops:      opts.Loops,
		frameDelay: opts.Delay,
		stop:       stop,
	})
	endErr := renderer.End()
	if runErr != nil {
		fmt.Fprintf(opts.Stderr, "write output: %v\n", runErr)
		return 1
	}
	if endErr != nil {
		fmt.Fprintf(opts.Stderr, "write output: %v\n", endErr)
		return 1
	}
	return 0
}

func listAnimations(opts Options, inventory animation.Inventory) int {
	for _, name := range availableAnimations(inventory) {
		var err error
		if desc := inventory[name].Metadata["description"]; desc != "" {
			_, err = fmt.Fprintf(opts.Stdout, "%s\t%s\n", name, desc)
		} else {
			_, err = fmt.Fprintln(opts.Stdout, name)
		}
		if err != nil {
			fmt.Fprintf(opts.Stderr, "write output: %v\n", err)
			return 1
		}
	}
	return 0
}

// writeFirstFrame writes the animation's first frame as raw text terminated
// by exactly one newline. No cursor or color sequences are emitted, so the
// output is stable in logs, pipes and containers started without a TTY.
func writeFirstFrame(w io.Writer, anim animation.Animation) error {
	if len(anim.Frames) == 0 {
		return nil
	}
	frame := bytes.TrimRight(anim.Frames[0], "\n")
	_, err := w.Write(append(frame[:len(frame):len(frame)], '\n'))
	return err
}

// availableAnimations returns the sorted list of animation names present in
// the inventory. Sorting keeps the -list output and error messages stable
// across runs and platforms.
func availableAnimations(inv animation.Inventory) []string {
	names := make([]string, 0, len(inv))
	for name := range inv {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// selectAnimation picks the animation name to play. The first non-empty
// positional argument wins; otherwise the default name is returned. The
// empty-string fallback is preserved so that an explicit `""` still defers
// to the default (handy for callers that pass through user input verbatim).
func selectAnimation(args []string, defaultName string) string {
	if len(args) > 0 && args[0] != "" {
		return args[0]
	}
	return defaultName
}

// pickAnimationName resolves the final animation name from all sources, with
// precedence: explicit -a/-animation flag > first positional arg > default.
// An empty flag value is treated as "unset" so users can still rely on the
// positional argument when the flag is absent.
func pickAnimationName(flagValue string, args []string, defaultName string) string {
	if flagValue != "" {
		return flagValue
	}
	return selectAnimation(args, defaultName)
}

// ResolveAnimation collapses the flag and positional argument sources into a
// single animation name, applying the precedence: explicit -a/-animation flag
// > first positional arg. An empty result defers to Run's default. main calls
// this so Run can take a single already-resolved name.
func ResolveAnimation(flagValue string, args []string) string {
	if flagValue != "" {
		return flagValue
	}
	if len(args) > 0 {
		return args[0]
	}
	return ""
}

// loopOptions bundles the runtime configuration for runLoop.
//
// stop is an optional channel that, when closed or sent to, causes runLoop
// to return at the next tick boundary. Tests inject a controllable channel;
// production code typically leaves it nil and lets installSignalHandler
// wire SIGINT/SIGTERM through registerSignalHandler instead.
type loopOptions struct {
	loops      int
	frameDelay time.Duration
	stop       <-chan os.Signal
}

// installSignalHandler registers SIGINT/SIGTERM forwarding and returns the
// channel plus a cleanup func. It is intentionally split from runLoop so the
// signal subscription happens *before* the renderer hides the cursor — that
// way Ctrl+C during the tiny window before runLoop starts still triggers the
// renderer.End() cleanup in Run and the terminal cursor is restored.
func installSignalHandler() (<-chan os.Signal, func()) {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, os.Interrupt, syscall.SIGTERM)
	return ch, func() { signal.Stop(ch) }
}

// runLoop drives the animation: it ticks the renderer at frameDelay,
// advances the rainbow color on each tick, and exits cleanly when opts.stop
// fires (or when the configured number of loops is reached). Returning from
// this function signals the caller to tear the renderer down.
func runLoop(renderer *render.Renderer, anim animation.Animation, opts loopOptions) error {
	frames := len(anim.Frames)
	if frames == 0 {
		return nil
	}

	ticker := time.NewTicker(opts.frameDelay)
	defer ticker.Stop()

	drawnInLoop := 0
	remainingLoops := opts.loops
	draw := func() (bool, error) {
		if err := renderer.Draw(anim); err != nil {
			return false, err
		}
		renderer.AdvanceColor()
		drawnInLoop++
		if drawnInLoop < frames {
			return false, nil
		}
		drawnInLoop = 0
		if remainingLoops > 0 {
			remainingLoops--
			return remainingLoops == 0, nil
		}
		return false, nil
	}

	done, err := draw()
	if err != nil || done {
		return err
	}

	for {
		select {
		case <-opts.stop:
			return nil
		case <-ticker.C:
			done, err := draw()
			if err != nil || done {
				return err
			}
		}
	}
}
