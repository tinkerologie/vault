// Command patchcoverage reports how many changed lines the tests cover, the
// number that Codecov's codecov/patch check gates on (#993). Run it through
// `make coverage-patch`, from the repository root.
//
// It follows Codecov's line rules closely: a line counts as covered only when
// every block and branch on it ran. On #991 it named the same uncovered lines
// and reported 94.38%, where Codecov reported 94.25%.
package main

import (
	"bufio"
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

const modulePrefix = "github.com/tinkerologie/vault/"

// measuredPaths are the source trees that codecov.yml assigns to a flag.
var measuredPaths = []string{"cmd", "internal", "web/src"}

var (
	hunkHeader  = regexp.MustCompile(`^@@ -\d+(?:,\d+)? \+(\d+)(?:,(\d+))? @@`)
	goBlock     = regexp.MustCompile(`^(.+):(\d+)\.\d+,(\d+)\.\d+ \d+ (\d+)$`)
	patchConfig = regexp.MustCompile(`(?m)^    patch:\n(?:^ {6,}.*\n)*?^ +target: (\d+)%`)
	sourceFile  = regexp.MustCompile(`\.(go|svelte|[cm]?[jt]sx?)$`)
	testFile    = regexp.MustCompile(`(_test\.go|\.test\.js)$|/testdata/`)
)

func main() {
	base := flag.String("base", "origin/main", "branch or commit to compare with")
	profile := flag.String("go", "coverage.out", "Go coverage profile")
	lcov := flag.String("lcov", "web/coverage/lcov.info", "web LCOV report")
	flag.Parse()

	ok, err := run(os.Stdout, *base, *profile, *lcov)
	if err != nil {
		fmt.Fprintln(os.Stderr, "patchcoverage:", err)
		os.Exit(2)
	}
	if !ok {
		os.Exit(1)
	}
}

func run(out io.Writer, base, profile, lcov string) (bool, error) {
	config, err := os.ReadFile("codecov.yml")
	if err != nil {
		return false, err
	}
	target, err := patchTarget(config)
	if err != nil {
		return false, err
	}
	changed, err := gitChanges(base)
	if err != nil {
		return false, err
	}
	covered, err := parseFile(profile, goProfile)
	if err != nil {
		return false, err
	}
	web, err := parseFile(lcov, lcovReport)
	if err != nil {
		return false, err
	}
	for file, lines := range web {
		covered[file] = lines
	}
	res, err := evaluate(".", changed, covered)
	if err != nil {
		return false, err
	}
	res.print(out, target)
	return res.passes(target), nil
}

// patchTarget reads the required percentage, so that codecov.yml stays the only
// place that sets it.
func patchTarget(config []byte) (int, error) {
	m := patchConfig.FindSubmatch(config)
	if m == nil {
		return 0, errors.New("codecov.yml has no coverage.status.patch target")
	}
	return strconv.Atoi(string(m[1]))
}

// gitChanges returns the lines added since the merge base, including changes
// that are not committed yet and new files that git does not track.
func gitChanges(base string) (map[string][]int, error) {
	mergeBase, err := git("merge-base", base, "HEAD")
	if err != nil {
		return nil, err
	}
	paths := append([]string{"--"}, measuredPaths...)
	diff, err := git(append([]string{"diff", "-U0", "--inter-hunk-context=0", "--no-color", "--no-ext-diff",
		"--src-prefix=a/", "--dst-prefix=b/", strings.TrimSpace(string(mergeBase))}, paths...)...)
	if err != nil {
		return nil, err
	}
	changed, err := changedLines(bytes.NewReader(diff))
	if err != nil {
		return nil, err
	}
	untracked, err := git(append([]string{"ls-files", "--others", "--exclude-standard"}, paths...)...)
	if err != nil {
		return nil, err
	}
	for file := range strings.Lines(string(untracked)) {
		file = strings.TrimSuffix(file, "\n")
		data, err := os.ReadFile(file)
		if err != nil {
			return nil, err
		}
		for n := range bytes.Count(data, []byte("\n")) + 1 {
			changed[file] = append(changed[file], n+1)
		}
	}
	return changed, nil
}

func git(args ...string) ([]byte, error) {
	cmd := exec.Command("git", append([]string{"-c", "core.quotepath=off"}, args...)...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git %s: %w: %s", args[0], err, bytes.TrimSpace(stderr.Bytes()))
	}
	return out, nil
}

// changedLines reads a zero-context diff and returns the added line numbers.
func changedLines(diff io.Reader) (map[string][]int, error) {
	changed := map[string][]int{}
	file, body := "", 0
	err := eachLine(diff, func(line string) error {
		switch {
		case body > 0 && strings.HasPrefix(line, "+"):
			body-- // an added line can itself look like a header
		case strings.HasPrefix(line, "+++ "):
			file = strings.TrimSuffix(strings.TrimPrefix(line, "+++ b/"), "\t")
		case strings.HasPrefix(line, "@@ "):
			m := hunkHeader.FindStringSubmatch(line)
			if m == nil {
				return fmt.Errorf("unexpected hunk header %q", line)
			}
			start, _ := strconv.Atoi(m[1])
			body = 1
			if m[2] != "" {
				body, _ = strconv.Atoi(m[2])
			}
			for n := range body {
				changed[file] = append(changed[file], start+n)
			}
		}
		return nil
	})
	return changed, err
}

// goProfile maps each line that holds a statement block to whether all of its
// blocks ran.
func goProfile(profile io.Reader) (map[string]map[int]bool, error) {
	type block struct {
		file, position string
		first, last    int
	}
	ran := map[block]bool{}
	err := eachLine(profile, func(line string) error {
		if line == "" || strings.HasPrefix(line, "mode: ") {
			return nil
		}
		m := goBlock.FindStringSubmatch(line)
		if m == nil {
			return fmt.Errorf("unexpected coverage line %q", line)
		}
		first, _ := strconv.Atoi(m[2])
		last, _ := strconv.Atoi(m[3])
		position, _, _ := strings.Cut(line, " ")
		b := block{strings.TrimPrefix(m[1], modulePrefix), position, first, last}
		ran[b] = ran[b] || m[4] != "0"
		return nil
	})
	covered := map[string]map[int]bool{}
	for b, hit := range ran {
		for n := b.first; n <= b.last; n++ {
			mark(covered, b.file, n, hit)
		}
	}
	return covered, err
}

// lcovReport does the same for the web report, whose paths start at web/.
func lcovReport(report io.Reader) (map[string]map[int]bool, error) {
	covered := map[string]map[int]bool{}
	file := ""
	err := eachLine(report, func(line string) error {
		kind, value, _ := strings.Cut(line, ":")
		switch kind {
		case "SF":
			file = "web/" + filepath.ToSlash(value)
		case "DA", "BRDA":
			fields := strings.Split(value, ",")
			n, err := strconv.Atoi(fields[0])
			if err != nil || len(fields) < 2 {
				return fmt.Errorf("unexpected LCOV line %q", line)
			}
			count := fields[1]
			if kind == "BRDA" {
				count = fields[len(fields)-1]
			}
			mark(covered, file, n, count != "0" && count != "-")
		}
		return nil
	})
	return covered, err
}

// mark records one block or branch. A single miss makes the line uncovered.
func mark(covered map[string]map[int]bool, file string, line int, hit bool) {
	if covered[file] == nil {
		covered[file] = map[int]bool{}
	}
	previous, seen := covered[file][line]
	covered[file][line] = hit && (previous || !seen)
}

type result struct {
	hit, total int
	missed     map[string][]int
	unmeasured []string
}

func evaluate(root string, changed map[string][]int, covered map[string]map[int]bool) (result, error) {
	res := result{missed: map[string][]int{}}
	for file, lines := range changed {
		if testFile.MatchString(file) || !sourceFile.MatchString(file) {
			continue
		}
		report, ok := covered[file]
		if !ok {
			res.unmeasured = append(res.unmeasured, file)
			continue
		}
		data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(file)))
		if err != nil {
			return res, err
		}
		source := strings.Split(string(data), "\n")
		for _, n := range lines {
			hit, counted := report[n]
			if !counted || n > len(source) || !hasCode(source[n-1]) {
				continue
			}
			res.total++
			if hit {
				res.hit++
			} else {
				res.missed[file] = append(res.missed[file], n)
			}
		}
	}
	slices.Sort(res.unmeasured)
	return res, nil
}

// hasCode is false for the lines inside a block that Codecov does not count.
func hasCode(line string) bool {
	line = strings.TrimSpace(line)
	return line != "" && line != "}" && !strings.HasPrefix(line, "//")
}

func (r result) passes(target int) bool {
	return r.hit*100 >= target*r.total
}

func (r result) print(out io.Writer, target int) {
	files := make([]string, 0, len(r.missed))
	for file := range r.missed {
		files = append(files, file)
	}
	slices.Sort(files)
	for _, file := range files {
		fmt.Fprintf(out, "not covered: %s:%s\n", file, formatLines(r.missed[file]))
	}
	for _, file := range r.unmeasured {
		fmt.Fprintf(out, "not in a local report: %s\n", file)
	}
	if len(r.unmeasured) > 0 {
		fmt.Fprintf(out, "The result leaves these files out. They have no statements, build only on another platform,\n"+
			"belong to a package outside COVERAGE_PKGS, or are web files outside the coverage include list.\n")
	}
	if r.total == 0 {
		fmt.Fprintf(out, "patch coverage: no measured lines changed\n")
		return
	}
	verdict := "pass"
	if !r.passes(target) {
		verdict = "FAIL"
	}
	if len(r.unmeasured) > 0 {
		verdict += fmt.Sprintf(" (%d changed files not measured)", len(r.unmeasured))
	}
	fmt.Fprintf(out, "patch coverage: %.2f%% (%d of %d changed lines), target %d%%: %s\n",
		float64(r.hit)*100/float64(r.total), r.hit, r.total, target, verdict)
}

// formatLines prints 1, 2, 3, 7 as "1-3, 7".
func formatLines(lines []int) string {
	var parts []string
	for i := 0; i < len(lines); {
		j := i
		for j+1 < len(lines) && lines[j+1] == lines[j]+1 {
			j++
		}
		part := strconv.Itoa(lines[i])
		if j > i {
			part += "-" + strconv.Itoa(lines[j])
		}
		parts = append(parts, part)
		i = j + 1
	}
	return strings.Join(parts, ", ")
}

func parseFile(name string, parse func(io.Reader) (map[string]map[int]bool, error)) (map[string]map[int]bool, error) {
	f, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	covered, err := parse(f)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	return covered, nil
}

func eachLine(r io.Reader, visit func(string) error) error {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(nil, 16<<20) // a diff can hold a minified line
	for scanner.Scan() {
		if err := visit(scanner.Text()); err != nil {
			return err
		}
	}
	return scanner.Err()
}
