package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/pprof/profile"
	"github.com/nvanbenschoten/benchdiff/google"
	"github.com/nvanbenschoten/benchdiff/ui"
	"github.com/pkg/errors"
	"github.com/spf13/pflag"
	"golang.org/x/perf/benchstat"
)

const usage = `usage: benchdiff [--old <commit>] [--new <commit>] [--old-env <key=value>] [--new-env <key=value>] [--roachprod <cluster>] <pkgs>...`

const helpString = `benchdiff automates the process of running and comparing Go microbenchmarks
across code changes and runtime configurations.

benchdiff runs all microbenchmarks in the specified packages against the old and
new commit or environment configuration. It then passes the benchmark output
through benchstat to compute statistics about the results. Environment options
override inherited variables only while running benchmark binaries, not while
building them.

By default, benchdiff outputs these results in a textual format. However, if the
--sheets flag is passed then it will upload the result to a Google Sheets
spreadsheet. To access this, users must have a Google service account. For
information, see https://cloud.google.com/iam/docs/service-accounts.

The Google service account must meet the following conditions:
1. The Google Sheets API must be enabled for the account's project
2. The Google Drive  API must be enabled for the account's project

When the --sheets flag is passed, benchdiff will search for a credentials file
containing the service account key using the GOOGLE_APPLICATION_CREDENTIALS
environment variable. See https://cloud.google.com/docs/authentication/production.

Options:
  -n, --new       <commit>  measure the difference between this commit and old (default HEAD)
  -o, --old       <commit>  measure the difference between this commit and new (default new~)
                            'lastmerge' selects the most recent merge commit.
      --new-env   <key=val> set an environment variable when running new; repeatable
      --old-env   <key=val> set an environment variable when running old; repeatable
                            with environment flags but no commits, compare HEAD to itself
  -r, --run       <regexp>  run only benchmarks matching regexp
  -c, --count     <n>       run tests and benchmarks n times (default 10)
  -d  --benchtime <d>       run each benchmark for duration d (default 1s)
      --cpuprofile          record and write cpu profiles
      --memprofile          record and write allocation profiles
      --mutexprofile        record and write mutex contention profiles
      --roachprod <cluster> run benchmarks on node 1 of an existing roachprod cluster
  -t, --threshold <n>       exit with code 0 if all regressions are below threshold, else 1
  -p, --previous-run <time> time of previous run; skip running benches and just (re)process previous run
      --post-checkout       an optional command to run after checking out each branch to
                            configure the git repo so that 'go build' succeeds
      --preview             show benchdiff text output while benchmarks are being run (default true)
  -b  --bazel               build the test binaries with bazel
      --cross     <platform> cross-compile with --config=cross<platform> (e.g. linux); requires --bazel
      --rebuild             rebuild test binaries instead of reusing ones cached
                            from an earlier run of the same commit
  -s  --sort      <order>   sort output by 'delta' (largest first) or 'name'
      --csv                 output the results in a csv format
      --html                output the results in an HTML table
      --sheets              output the results to a new Google Sheets document
      --help                display this help

Example invocations:
  $ benchdiff --sheets ./pkg/...
  $ benchdiff --old=master~ --new=master --threshold=0.2 ./pkg/kv ./pkg/storage/...
  $ benchdiff --old-env=FEATURE=false --new-env=FEATURE=true ./pkg/kv/...
  $ benchdiff --new=d1fbdb2 --run=Datum --count=2 --csv ./pkg/sql/...
  $ benchdiff --roachprod=user-bench --cpuprofile ./pkg/util/uuid
  $ benchdiff --new=6299bd4 --sheets --post-checkout='dev generate go' ./pkg/workload/...`

// TODO: it's unclear whether G Suite Domain-wide Delegation is required for the
// Google service account. If it is, add the following requirement to the help
// text above.
//   3. G Suite Domain-wide Delegation must be enabled. See
//    https://developers.google.com/identity/protocols/OAuth2ServiceAccount#delegatingauthority.

type outputFmt int

const (
	_ outputFmt = iota
	// Output the benchmark comparison in a text format to stdout.
	//
	// Example:
	//   name         old time/op    new time/op    delta
	//   String-8       68.6ns ± 0%    68.2ns ± 0%   ~     (p=1.000 n=1+1)
	//   FromBytes-8    4.92ns ± 0%    4.97ns ± 0%   ~     (p=1.000 n=1+1)
	text
	// Output the benchmark comparison in a csv format to stdout.
	//
	// Example:
	//   name,old time/op (ns/op),±,new time/op (ns/op),±,delta,±
	//   String-8,6.82000E+01,0%,6.76000E+01,0%,~,(p=1.000 n=1+1)
	//   FromBytes-8,5.01000E+00,0%,4.95000E+00,0%,~,(p=1.000 n=1+1)
	csv
	// Output the benchmark comparison in an HTML format to stdout.
	//
	// Example:
	//   <table class='benchstat oldnew'>
	//   <tr class='configs'><th><th>old<th>new
	//   <tbody>
	//   <tr><th><th colspan='2' class='metric'>time/op<th>delta
	//   <tr class='unchanged'><td>String-8<td>70.1ns ± 0%<td>69.6ns ± 0%<td class='nodelta'>~<td class='note'>(p=1.000 n=1&#43;1)
	//   <tr class='unchanged'><td>FromBytes-8<td>5.42ns ± 0%<td>5.05ns ± 0%<td class='nodelta'>~<td class='note'>(p=1.000 n=1&#43;1)
	//   <tr><td>&nbsp;
	//   </tbody>
	//   </table>
	html
	// Output the benchmark comaprison in a Google Sheets format and print
	// the sheet's URL to stdout. When in this mode, the comparison is also
	// printed as text to stdout.
	//
	// Example:
	//   name         old time/op    new time/op    delta
	//   String-8       68.6ns ± 0%    68.2ns ± 0%   ~     (p=1.000 n=1+1)
	//   FromBytes-8    4.92ns ± 0%    4.97ns ± 0%   ~     (p=1.000 n=1+1)
	//
	//   generated sheet: https://docs.google.com/spreadsheets/...
	sheets
)

const (
	timeFormat          = "2006-01-02T15_04_05Z07:00"
	workspaceTimeFormat = "060102150405"
)

func main() {
	if err := run(context.Background()); err != nil {
		fmt.Fprintf(os.Stderr, "fatal: %s\n", err)
		os.Exit(1)
	}
}

func run(ctx context.Context) error {
	var help, outCSV, outHTML, outSheets bool
	var oldRef, newRef, order, postChck, runPattern, benchTime, previousRun, roachprodCluster string
	var oldEnvValues, newEnvValues []string
	var itersPerTest int
	var cpuProfile, memProfile, mutexProfile bool
	var threshold float64
	var useBazel, rebuild bool
	var cross string
	var preview bool

	pflag.Usage = func() { fmt.Fprintln(os.Stderr, usage) }
	pflag.BoolVarP(&help, "help", "h", false, "")
	pflag.BoolVarP(&outCSV, "csv", "", false, "")
	pflag.BoolVarP(&outHTML, "html", "", false, "")
	pflag.BoolVarP(&outSheets, "sheets", "", false, "")
	pflag.BoolVarP(&useBazel, "bazel", "b", false, "")
	pflag.StringVar(&cross, "cross", "", "")
	pflag.BoolVar(&rebuild, "rebuild", false, "")
	pflag.StringVarP(&oldRef, "old", "o", "", "")
	pflag.StringVarP(&newRef, "new", "n", "", "")
	pflag.StringArrayVar(&oldEnvValues, "old-env", nil, "")
	pflag.StringArrayVar(&newEnvValues, "new-env", nil, "")
	pflag.StringVarP(&order, "sort", "s", "delta", "")
	pflag.StringVarP(&postChck, "post-checkout", "", "", "")
	pflag.StringVarP(&runPattern, "run", "r", ".", "")
	pflag.IntVarP(&itersPerTest, "count", "c", 10, "")
	pflag.StringVarP(&benchTime, "benchtime", "d", "", "")
	pflag.BoolVarP(&cpuProfile, "cpuprofile", "", false, "")
	pflag.BoolVarP(&memProfile, "memprofile", "", false, "")
	pflag.BoolVarP(&mutexProfile, "mutexprofile", "", false, "")
	pflag.StringVar(&roachprodCluster, "roachprod", "", "")
	pflag.Float64VarP(&threshold, "threshold", "t", -1, "")
	pflag.StringVarP(&previousRun, "previous-run", "p", "", "")
	pflag.BoolVarP(&preview, "preview", "", true, "")
	pflag.Parse()
	prArgs := pflag.Args()

	if help {
		return runHelp(ctx)
	}
	if len(prArgs) == 0 && previousRun == "" {
		return runHelp(ctx)
	}
	pkgFilter := prArgs
	sort.Strings(pkgFilter)

	if cross != "" {
		if cross != "linux" {
			return errors.Errorf("--cross: unsupported platform %q; only \"linux\" is supported", cross)
		}
		if !useBazel {
			return errors.New("--cross requires --bazel (-b)")
		}
	}

	oldEnv, err := parseEnvOverrides(oldEnvValues)
	if err != nil {
		return errors.Wrap(err, "parsing --old-env")
	}
	newEnv, err := parseEnvOverrides(newEnvValues)
	if err != nil {
		return errors.Wrap(err, "parsing --new-env")
	}

	// Parse the output format.
	var out outputFmt
	var srv *google.Service
	switch {
	case outCSV:
		if outHTML {
			return errors.New("--csv and --html incompatible")
		} else if outSheets {
			return errors.New("--csv and --sheets incompatible")
		}
		out = csv
	case outHTML:
		if outSheets {
			return errors.New("--html and --sheets incompatible")
		}
		out = html
	case outSheets:
		out = sheets
		// Init the Google service ASAP to detect credential issues.
		if srv, err = google.New(ctx); err != nil {
			return err
		}
	default:
		out = text
	}

	// Environment-only comparisons run the current binary under two runtime
	// configurations. Explicit commit flags retain the existing ref defaults.
	envComparison := len(oldEnv) > 0 || len(newEnv) > 0
	oldRefSpecified := pflag.Lookup("old").Changed
	newRefSpecified := pflag.Lookup("new").Changed
	if envComparison && !oldRefSpecified && !newRefSpecified {
		oldRef, newRef = "HEAD", "HEAD"
	}

	// Parse the specified git refs.
	oldRef, newRef, err = parseGitRefs(oldRef, newRef)
	if err != nil {
		return err
	}
	oldSubject, err := subjectForRef(oldRef)
	if err != nil {
		return err
	}
	newSubject, err := subjectForRef(newRef)
	if err != nil {
		return err
	}

	// Pick one timestamp for the entire comparison. Besides identifying the
	// output files, it gives this invocation an isolated local workspace.
	runTime := time.Now().UTC()
	if previousRun != "" {
		runTime, err = time.Parse(timeFormat, previousRun)
		if err != nil {
			return err
		}
	}

	// Build the benchmark suites.
	isolateArtifacts := envComparison || oldRef == newRef
	oldSuite := makeBenchSuite("old", oldRef, oldSubject, oldEnv, useBazel, cross, isolateArtifacts)
	newSuite := makeBenchSuite("new", newRef, newSubject, newEnv, useBazel, cross, isolateArtifacts)
	oldSuite.setWorkspace(runTime)
	newSuite.setWorkspace(runTime)
	defer oldSuite.close()
	defer newSuite.close()

	printHeader(os.Stdout, oldSuite, newSuite)

	if previousRun == "" {
		var runner benchRunner = localBenchRunner{}
		if roachprodCluster != "" {
			runner, err = newRoachprodBenchRunner(roachprodCluster)
			if err != nil {
				return err
			}
		}

		if err := buildBenches(ctx, pkgFilter, postChck, runTime, rebuild, &oldSuite, &newSuite); err != nil {
			return err
		}
		if err := runner.Prepare(ctx, &oldSuite, &newSuite); err != nil {
			return err
		}

		// Run the benchmarks.
		tests := oldSuite.intersectTests(&newSuite)
		err = runCmpBenches(
			ctx, runner, &oldSuite, &newSuite, tests.sorted(), runPattern,
			benchTime, cpuProfile, memProfile, mutexProfile, itersPerTest, preview,
		)
		if err != nil {
			return err
		}
	} else {
		// Find output files for the given run.
		// Install existing artifacts into benchSuites.
		oldSuite.outFile, err = os.Open(oldSuite.getOutputFile(runTime))
		if os.IsNotExist(err) {
			// Existing results predate per-invocation workspaces.
			oldSuite.setWorkspace(time.Time{})
			newSuite.setWorkspace(time.Time{})
			oldSuite.outFile, err = os.Open(oldSuite.getOutputFile(runTime))
		}
		if err != nil {
			return err
		}
		newSuite.outFile, err = os.Open(newSuite.getOutputFile(runTime))
		if err != nil {
			return err
		}

		fmt.Fprintf(os.Stderr, "Found previous run; old=%s, new=%s\n", oldSuite.outFile.Name(), newSuite.outFile.Name())
	}
	// Process the benchmark output.
	res, err := processBenchOutput(ctx, os.Stdout, &oldSuite, &newSuite, order == "name", out, pkgFilter, srv)
	if err != nil {
		return err
	}
	logProfileLocations(&oldSuite, &newSuite, cpuProfile, memProfile, mutexProfile)

	// Determine whether any tests exceeded the allowable regression threshold.
	return checkPassing(threshold, res)
}

func runHelp(ctx context.Context) error {
	fmt.Fprintln(os.Stderr, usage)
	fmt.Fprintln(os.Stderr)
	fmt.Fprintln(os.Stderr, helpString)
	return nil
}

func parseGitRefs(oldRef, newRef string) (string, string, error) {
	var err error
	if newRef == "" {
		newRef, err = getCurRef()
		if err != nil {
			return "", "", err
		}
	} else {
		newRef, err = getRefAsSHA(newRef)
		if err != nil {
			return "", "", err
		}
	}
	newRef = shortenRef(newRef)
	if ok, err := checkValidRef(newRef); err != nil {
		return "", "", err
	} else if !ok {
		return "", "", errors.Errorf("invalid git ref %q", newRef)
	}

	if oldRef == "" {
		oldRef, err = getPrevRef(newRef)
		if err != nil {
			return "", "", err
		}
	} else if oldRef == "lastmerge" {
		oldRef, err = capture("git", "log", "-n", "1", "--merges", "--format=%H", newRef)
	} else {
		oldRef, err = getRefAsSHA(oldRef)
		if err != nil {
			return "", "", err
		}
	}
	oldRef = shortenRef(oldRef)
	if ok, err := checkValidRef(oldRef); err != nil {
		return "", "", err
	} else if !ok {
		return "", "", errors.Errorf("invalid git ref %q", oldRef)
	}

	return oldRef, newRef, nil
}

func buildBenches(
	ctx context.Context,
	pkgFilter []string,
	postChck string,
	runTime time.Time,
	rebuild bool,
	bss ...*benchSuite,
) error {
	// Get the current branch so we can revert to it after, if possible.
	if ref, ok, err := getCurSymbolicRef(); err != nil {
		return err
	} else if ok {
		defer checkoutRef(ref, "")
	}
	// Suites with the same ref share binaries, so rebuild each at most once.
	rebuilt := make(map[string]bool)
	for _, bs := range bss {
		cacheDir := testBinCacheDir(bs.ref, bs.useBazel, bs.cross, pkgFilter, postChck)
		if err := bs.build(pkgFilter, postChck, runTime, rebuild && !rebuilt[cacheDir]); err != nil {
			return err
		}
		rebuilt[cacheDir] = true
	}
	return nil
}

func runCmpBenches(
	ctx context.Context,
	runner benchRunner,
	bs1, bs2 *benchSuite,
	tests []string,
	runPattern, benchTime string,
	cpuProfile, memProfile, mutexProfile bool,
	itersPerTest int,
	preview bool,
) error {
	w := ui.NewWriter(os.Stderr)
	for i, t := range tests {
		pkg := testBinToPkg(t)
		m := w.GetMark()
		run := benchRun{
			test:         t,
			runPattern:   runPattern,
			benchTime:    benchTime,
			cpuProfile:   cpuProfile,
			memProfile:   memProfile,
			mutexProfile: mutexProfile,
		}

		// Log the command invocation once per test for each suite.
		for _, b := range []*benchSuite{bs1, bs2} {
			cmd, err := runner.Command(b, run)
			if err != nil {
				return errors.Wrap(err, "building benchmark command")
			}
			if err := logRunCommand(b.getRunFile(b.timestamp), cmd.env, cmd.args); err != nil {
				return errors.Wrap(err, "logging run command")
			}
		}

		for j := 0; j < itersPerTest; j++ {
			err := func() error {
				w.ClearToMark(m)
				if preview && j > 0 {
					_, err := processBenchOutput(ctx, w, bs1, bs2, true, text, tests, nil)
					if err != nil {
						return err
					}
					fmt.Fprintln(w)
				}

				pkgFrac := ui.Fraction(i+1, len(tests))
				iterFrac := ui.Fraction(j+1, itersPerTest)

				spinner := ui.StartSpinner(w, fmt.Sprintf(
					"running benchmarks:\npkg=%s iter=%s %s", pkgFrac, iterFrac, pkg,
				))
				defer spinner.Stop()

				for _, b := range []*benchSuite{bs1, bs2} {
					if err := b.unlinkProfiles(); err != nil {
						return err
					}
				}

				// Interleave test suite runs instead of using -count=itersPerTest. The
				// idea is that this reduces the chance that we pick up external noise
				// with a time correlation.
				for _, b := range []*benchSuite{bs1, bs2} {
					spinner.Update(" " + b.ref)
					if err := runSingleBench(ctx, runner, b, run); err != nil {
						return err
					}
					if err := b.mergeProfiles(cpuProfile, memProfile, mutexProfile); err != nil {
						return err
					}
				}
				return nil
			}()
			if err != nil {
				return err
			}
		}
		w.ClearToMark(m)
	}
	return nil
}

func runSingleBench(
	ctx context.Context, runner benchRunner, bs *benchSuite, run benchRun,
) error {
	if err := runner.Run(ctx, bs, run); err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			if exitErr.ExitCode() == 1 {
				// Assume exit code 1 corresponds to a benchmark failure.
				fmt.Fprintln(os.Stderr, "  saw one or more benchmark failures")
			} else {
				return errors.Wrapf(err, "error running benchmark: %s", exitErr.Stderr)
			}
		} else {
			return errors.Wrap(err, "error running benchmark")
		}
	}
	return nil
}

func (bs *benchSuite) unlinkProfiles() error {
	if err := bs.ensureProfileDirs(); err != nil {
		return err
	}
	if err := os.RemoveAll(bs.profileRunDir()); err != nil {
		return err
	}
	return os.MkdirAll(bs.profileRunDir(), 0744)
}

func (bs *benchSuite) mergeProfiles(cpuProfile, memProfile, mutexProfile bool) error {
	if !cpuProfile && !memProfile && !mutexProfile {
		return nil
	}
	if err := bs.ensureProfileDirs(); err != nil {
		return err
	}
	entries, err := os.ReadDir(bs.profileRunDir())
	if err != nil {
		return err
	}
	if len(entries) == 0 {
		return errors.New("no profile files created by benchmark run")
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		srcPath := filepath.Join(bs.profileRunDir(), name)
		destPath := filepath.Join(bs.profileMergedDir(), name)
		var srcs []*profile.Profile
		if _, err := os.Stat(destPath); err == nil {
			mergedBytes, err := os.ReadFile(destPath)
			if err != nil {
				return err
			}
			p, err := profile.Parse(bytes.NewReader(mergedBytes))
			if err != nil {
				return err
			}
			srcs = append(srcs, p)
		} else if !os.IsNotExist(err) {
			return err
		}
		newBytes, err := os.ReadFile(srcPath)
		if err != nil {
			return err
		}
		p, err := profile.Parse(bytes.NewReader(newBytes))
		if err != nil {
			return err
		}
		srcs = append(srcs, p)
		merged, err := profile.Merge(srcs)
		if err != nil {
			return err
		}
		f, err := os.Create(destPath)
		if err != nil {
			return err
		}
		if err := merged.Write(f); err != nil {
			_ = f.Close()
			return err
		}
		if err := f.Close(); err != nil {
			return err
		}
	}
	return nil
}

func (bs *benchSuite) buildBenchArgs(
	test, runPattern, benchTime string, cpuProfile, memProfile, mutexProfile bool,
) []string {
	return bs.buildBenchArgsAt(
		test, bs.getTestBinary(test), bs.profileRunDir(), runPattern, benchTime,
		cpuProfile, memProfile, mutexProfile,
	)
}

// buildBenchArgsAt builds a benchmark invocation using explicit binary and
// profile paths. Remote runners use this to preserve the benchmark semantics
// while replacing paths that only exist on the local machine.
func (bs *benchSuite) buildBenchArgsAt(
	test, bin, profileDir, runPattern, benchTime string,
	cpuProfile, memProfile, mutexProfile bool,
) []string {

	// Determine whether the binary has a --logtostderr flag. Use CombinedOutput
	// and ignore the error because --help creates a failed error status. If there
	// is a real error we'll hit it below.
	cmd := exec.Command(bs.getTestBinary(test), "--help")
	cmd.Env = commandEnv(os.Environ(), bs.env)
	out, _ := cmd.CombinedOutput()
	hasLogToStderr := bytes.Contains(out, []byte("logtostderr"))

	args := []string{bin, "-test.run", "-", "-test.bench", runPattern, "-test.benchmem"}
	if benchTime != "" {
		args = append(args, "-test.benchtime", benchTime)
	}
	if cpuProfile {
		args = append(args, "-test.cpuprofile", filepath.Join(profileDir, cpuProfileName))
	}
	if memProfile {
		// TODO(nvanbenschoten): consider passing -test.memprofilerate=1.
		args = append(args, "-test.memprofile", filepath.Join(profileDir, memProfileName))
	}
	if mutexProfile {
		args = append(args, "-test.mutexprofile", filepath.Join(profileDir, mutexProfileName))
	}
	if hasLogToStderr {
		args = append(args, "--logtostderr", "NONE")
	}
	return args
}

// logRunCommand writes the benchmark invocation to the run file.
func logRunCommand(path string, env, args []string) error {
	// Build the command as a single line with quoted arguments.
	command := make([]string, 0, len(env)+len(args)+1)
	if len(env) > 0 {
		command = append(command, "env")
		command = append(command, env...)
	}
	command = append(command, args...)
	quoted := make([]string, len(command))
	for i, arg := range command {
		quoted[i] = strconv.Quote(arg)
	}
	return os.WriteFile(path, []byte(strings.Join(quoted, " ")+"\n"), 0644)
}

func processBenchOutput(
	ctx context.Context,
	w io.Writer,
	oldSuite, newSuite *benchSuite,
	byName bool, // instead of by delta reversed
	out outputFmt,
	pkgFilter []string,
	srv *google.Service,
) ([]*benchstat.Table, error) {
	// We're going to be reading the output files, so seek to the beginning.
	oldSuite.outFile.Seek(0, io.SeekStart)
	newSuite.outFile.Seek(0, io.SeekStart)

	// Compute the benchmark comparison results.
	var c benchstat.Collection
	c.Alpha = 0.05
	if byName {
		c.Order = benchstat.ByName
	} else {
		c.Order = benchstat.Reverse(benchstat.ByDelta) // best, first
	}
	if err := c.AddFile("old", oldSuite.outFile); err != nil {
		return nil, err
	}
	if err := c.AddFile("new", newSuite.outFile); err != nil {
		return nil, err
	}
	tables := c.Tables()

	// Output the results.
	switch out {
	case text:
		benchstat.FormatText(w, tables)
	case csv:
		// If norange is true, suppress the range information for each data item.
		// If norange is false, insert a "±" in the appropriate columns of the header row.
		norange := false
		benchstat.FormatCSV(w, tables, norange)
	case html:
		var buf bytes.Buffer
		benchstat.FormatHTML(&buf, tables)
		io.Copy(w, &buf)
	case sheets:
		// When outputting a Google sheet, also output as text first.
		benchstat.FormatText(w, tables)

		sheetName := fmt.Sprintf("benchdiff: %s (%s -> %s)",
			strings.Join(pkgFilter, " "), oldSuite.ref, newSuite.ref)
		url, err := srv.CreateSheet(ctx, sheetName, tables)
		if err != nil {
			return nil, err
		}
		fmt.Printf("\ngenerated sheet: %s\n", url)
	default:
		panic("unexpected")
	}
	return tables, nil
}

func logProfileLocations(bs1, bs2 *benchSuite, cpuProfile, memProfile, mutexProfile bool) {
	if !cpuProfile && !memProfile && !mutexProfile {
		return
	}
	entries, err := os.ReadDir(bs1.profileMergedDir())
	if err != nil {
		return
	}
	var names []string
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		names = append(names, entry.Name())
	}
	sort.Strings(names)
	for _, name := range names {
		label := name
		switch name {
		case cpuProfileName:
			label = "cpu"
		case memProfileName:
			label = "mem"
		case mutexProfileName:
			label = "mutex"
		}
		fmt.Printf("\nwrote merged %s profile to:\n  old=%s\n  new=%s\n",
			label, bs1.profileMergedPath(name), bs2.profileMergedPath(name))
	}
}

func checkPassing(thresh float64, tables []*benchstat.Table) error {
	if thresh < 0 {
		return nil
	}
	threshPct := thresh * 100
	for _, table := range tables {
		for _, row := range table.Rows {
			worse := row.Change == -1
			exceededThresh := math.Abs(row.PctDelta) > threshPct
			if worse && exceededThresh {
				return errors.Errorf("%s regression in %s of %s exceeded threshold of %.2f%%",
					table.Metric, row.Benchmark, row.Delta, threshPct)
			}
		}
	}
	return nil
}

type benchSuite struct {
	side             string
	ref              string
	subject          string // commit subject
	env              []string
	artDir           string
	timestamp        time.Time
	workspaceTime    time.Time
	isolateArtifacts bool
	outFile          *os.File
	binDir           string
	useBazel         bool
	cross            string
	testFiles        fileSet
}
type fileSet map[string]struct{}

const (
	cpuProfileName   = "cpu.prof"
	memProfileName   = "mem.pb.gz"
	mutexProfileName = "mutex.prof"
)

func makeBenchSuite(
	side, ref, subject string, env []string, useBazel bool, cross string, isolateArtifacts bool,
) benchSuite {
	bs := benchSuite{
		side:      side,
		ref:       ref,
		subject:   subject,
		env:       env,
		testFiles: make(fileSet),
		useBazel:  useBazel,
		cross:     cross,
	}
	bs.isolateArtifacts = isolateArtifacts
	bs.setWorkspace(time.Time{})
	return bs
}

func (bs *benchSuite) setWorkspace(t time.Time) {
	bs.workspaceTime = t
	bs.artDir = testArtifactsDirAt(t, bs.ref)
	if bs.isolateArtifacts {
		bs.artDir = filepath.Join(bs.artDir, artifactNamespace(bs.side, bs.env))
	}
}

func (bs *benchSuite) build(
	pkgFilter []string, postChck string, t time.Time, rebuild bool,
) (err error) {
	if len(bs.testFiles) != 0 {
		panic("benchSuite already built")
	}

	// Create the artifacts directory. Environment comparisons and same-ref
	// comparisons use a side-specific namespace to prevent output and profile
	// collisions while continuing to share the compiled binary cache.
	if err = os.MkdirAll(bs.artDir, 0744); err != nil {
		return err
	}
	if err = bs.ensureProfileDirs(); err != nil {
		return err
	}

	// Create output file: ./benchdiff/<ref>/artifacts/out.<time>
	bs.timestamp = t
	outFileName := bs.getOutputFile(t)
	bs.outFile, err = os.OpenFile(outFileName, os.O_RDWR|os.O_CREATE, 0644)
	if err != nil {
		return err
	}

	// Reuse the binaries already built for this ref and build configuration.
	// Unlike outputs and profiles, they are shared across runs.
	cacheDir := testBinCacheDir(bs.ref, bs.useBazel, bs.cross, pkgFilter, postChck)
	if !rebuild {
		cachedDir, ok, err := currentBuild(cacheDir)
		if err != nil {
			return errors.Wrap(err, "looking for cached test binaries")
		}
		if ok {
			bs.binDir = cachedDir
			return bs.loadTestFiles()
		}
	}
	buildDir, err := newBuildDir(cacheDir)
	if err != nil {
		return errors.Wrap(err, "creating test binary directory")
	}
	// If the binaries are not generated successfully, delete the build so its
	// partial contents are never published.
	defer func() {
		if err != nil {
			_ = os.RemoveAll(buildDir)
		}
	}()

	if err := checkoutRef(bs.ref, postChck); err != nil {
		return err
	}

	// Determine which packages to build.
	pkgs, err := expandPackages(pkgFilter)
	if err != nil {
		return err
	}

	w := ui.NewWriter(os.Stderr)
	spinner := ui.StartSpinner(w, fmt.Sprintf(
		"building benchmark binaries for %s: %.50s [bazel=%t] ", bs.ref, bs.subject, bs.useBazel,
	))
	defer spinner.Stop()
	buildTestBin := buildTestBinWithGo
	if bs.useBazel {
		var extraBazelArgs []string
		if bs.cross != "" {
			extraBazelArgs = []string{"--config=cross" + bs.cross}
		}
		buildTestBin = func(pkg, dst string) (string, bool, error) {
			return buildTestBinWithBazel(pkg, dst, extraBazelArgs)
		}
	}
	for i, pkg := range pkgs {
		spinner.Update(ui.Fraction(i, len(pkgs)))
		if testBin, ok, err := buildTestBin(pkg, buildDir); err != nil {
			return err
		} else if ok {
			bs.testFiles[testBin] = struct{}{}
		}
		spinner.Update(ui.Fraction(i+1, len(pkgs)))
	}
	if err := publishBuild(cacheDir, buildDir); err != nil {
		return errors.Wrap(err, "publishing test binaries")
	}
	bs.binDir = buildDir
	return nil
}

// loadTestFiles records the test binaries in a previously built bs.binDir.
func (bs *benchSuite) loadTestFiles() error {
	files, err := os.ReadDir(bs.binDir)
	if err != nil {
		return err
	}
	for _, f := range files {
		if f.IsDir() {
			if !strings.HasSuffix(f.Name(), ".bazel") {
				return errors.Errorf("unexpected directory %q", f.Name())
			}
			continue
		}
		bs.testFiles[f.Name()] = struct{}{}
	}
	return nil
}

func (bs *benchSuite) close() {
	if bs.outFile != nil {
		_ = bs.outFile.Close()
	}
}

func (bs *benchSuite) getOutputFile(t time.Time) string {
	return filepath.Join(bs.artDir, "out."+t.Format(timeFormat))
}

func (bs *benchSuite) getRunFile(t time.Time) string {
	return filepath.Join(bs.artDir, "run."+t.Format(timeFormat))
}

func (bs *benchSuite) profilesDir() string {
	return filepath.Join(bs.artDir, "profiles")
}

func (bs *benchSuite) profileRunDir() string {
	return filepath.Join(bs.profilesDir(), "run")
}

func (bs *benchSuite) profileMergedDir() string {
	return filepath.Join(bs.profilesDir(), "merged")
}

func (bs *benchSuite) profileRunPath(name string) string {
	return filepath.Join(bs.profileRunDir(), name)
}

func (bs *benchSuite) profileMergedPath(name string) string {
	return filepath.Join(bs.profileMergedDir(), name)
}

func (bs *benchSuite) ensureProfileDirs() error {
	if err := os.MkdirAll(bs.profileRunDir(), 0744); err != nil {
		return err
	}
	return os.MkdirAll(bs.profileMergedDir(), 0744)
}

func (bs *benchSuite) getTestBinary(bin string) string {
	return filepath.Join(bs.binDir, bin)
}

func (bs *benchSuite) intersectTests(bs2 *benchSuite) fileSet {
	intersect := make(fileSet)
	for f := range bs.testFiles {
		if _, ok := bs2.testFiles[f]; ok {
			intersect[f] = struct{}{}
		}
	}
	return intersect
}

func (fs fileSet) sorted() []string {
	s := make([]string, 0, len(fs))
	for t := range fs {
		s = append(s, t)
	}
	sort.Strings(s)
	return s
}

func printHeader(w io.Writer, oldSuite, newSuite benchSuite) {
	fmt.Fprintf(w, "old:  %s %.50s\n", oldSuite.ref, oldSuite.subject)
	if len(oldSuite.env) > 0 {
		fmt.Fprintf(w, "      env: %s\n", strings.Join(oldSuite.env, " "))
	}
	fmt.Fprintf(w, "new:  %s %.50s\n", newSuite.ref, newSuite.subject)
	if len(newSuite.env) > 0 {
		fmt.Fprintf(w, "      env: %s\n", strings.Join(newSuite.env, " "))
	}
	fmt.Fprintf(w, "args: %s\n\n", strings.Join(func() []string {
		quoted := make([]string, 1+len(os.Args[1:]))
		quoted[0] = "benchdiff"
		for i, arg := range os.Args[1:] {
			quoted[1+i] = strconv.Quote(arg)
		}
		return quoted
	}(), " "))
}
