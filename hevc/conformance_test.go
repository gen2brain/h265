package hevc

import (
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// The JCT-VC corpora are large and live outside the repository.
// CONFORMANCE_DIR is a colon separated list of corpora; the one holding a
// fluster checkout with its resources downloaded beside it is the one these
// suites read.
func conformanceDirs(t *testing.T) []string {
	t.Helper()

	env := os.Getenv("CONFORMANCE_DIR")
	if env == "" {
		t.Skip("set CONFORMANCE_DIR")
	}

	return strings.Split(env, ":")
}

func conformanceRoot(t *testing.T) string {
	t.Helper()

	for _, dir := range conformanceDirs(t) {
		if _, err := os.Stat(filepath.Join(dir, "fluster")); err == nil {
			return dir
		}
	}

	t.Skip("no JCT-VC corpus in CONFORMANCE_DIR")

	return ""
}

// conformanceSuite is one downloaded corpus and the tally it currently reaches.
// Raise baseline whenever the tally improves, so a regression fails rather than
// passing quietly.
type conformanceSuite struct {
	name     string
	baseline int
}

var conformanceSuites = []conformanceSuite{
	{"JCT-VC-HEVC_V1", 147},
	{"JCT-VC-RExt", 22},
}

func (s conformanceSuite) manifest(root string) string {
	return filepath.Join(root, "fluster/test_suites/h.265", s.name+".json")
}

func (s conformanceSuite) dir(root string) string {
	return filepath.Join(root, "conformance", s.name)
}

type conformanceVector struct {
	Name   string `json:"name"`
	Input  string `json:"input_file"`
	Result string `json:"result"`
}

func conformanceVectors(t *testing.T, s conformanceSuite, root string) []conformanceVector {
	t.Helper()

	b, err := os.ReadFile(s.manifest(root))
	if err != nil {
		t.Skipf("no conformance manifest at %s", s.manifest(root))
	}

	var suite struct {
		Vectors []conformanceVector `json:"test_vectors"`
	}

	if err := json.Unmarshal(b, &suite); err != nil {
		t.Fatal(err)
	}

	return suite.Vectors
}

func conformanceStream(dir string, v conformanceVector) string {
	p := filepath.Join(dir, v.Name, v.Input)
	if _, err := os.Stat(p); err == nil {
		return p
	}

	all, _ := filepath.Glob(filepath.Join(dir, v.Name, "*"))

	for _, m := range all {
		switch filepath.Ext(m) {
		case ".bit", ".bin", ".hevc":
			return m
		}
	}

	return ""
}

// decodeMD5 returns the digest of the decoded output in the same layout the
// manifest records, which is what FFmpeg writes with -f rawvideo.
func decodeMD5(data []byte) (digest string, err error) {
	// A panic is a decoder bug rather than a bad stream, so it is caught to
	// keep the sweep going but reported as itself.
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v", r)
		}
	}()

	var d Decoder

	if n, err := strconv.Atoi(os.Getenv("CONFORMANCE_FRAMES")); err == nil {
		d.FrameThreads(n)
	}

	h := md5.New()

	for _, nal := range SplitAnnexB(data) {
		out, err := d.DecodeNAL(nal)
		if err != nil {
			return "", err
		}

		for _, p := range out {
			h.Write(planarYUV(p))
		}
	}

	for _, p := range d.Flush() {
		h.Write(planarYUV(p))
	}

	return hex.EncodeToString(h.Sum(nil)), nil
}

// TestConformance reports how the decoder stands against the JCT-VC HEVC v1
// vectors. It is a scoreboard rather than a gate: it logs the tally and fails
// only if a stream that was passing stops.
func TestConformance(t *testing.T) {
	if testing.Short() {
		t.Skip("conformance corpus is large")
	}

	root := conformanceRoot(t)

	for _, suite := range conformanceSuites {
		t.Run(suite.name, func(t *testing.T) {
			runConformance(t, suite, root)
		})
	}
}

func runConformance(t *testing.T, suite conformanceSuite, root string) {
	t.Helper()

	var exact, wrong, broken, absent int

	var passing, failing []string

	errs := map[string]int{}

	for _, v := range conformanceVectors(t, suite, root) {
		stream := conformanceStream(suite.dir(root), v)
		if stream == "" {
			absent++

			continue
		}

		data, err := os.ReadFile(stream)
		if err != nil {
			absent++

			continue
		}

		got, err := decodeMD5(data)

		switch {
		case err != nil:
			broken++

			errs[err.Error()]++

			failing = append(failing, v.Name+" (error)")
		case got == v.Result:
			exact++

			passing = append(passing, v.Name)
		default:
			wrong++

			failing = append(failing, v.Name)
		}
	}

	sort.Strings(passing)
	sort.Strings(failing)

	t.Logf("%s: exact=%d wrong=%d error=%d absent=%d", suite.name, exact, wrong, broken, absent)

	for k, n := range errs {
		t.Logf("  %3d x %s", n, k)
	}

	if len(passing) > 0 {
		t.Logf("  exact: %v", passing)
	}

	for _, n := range failing {
		t.Logf("  not yet: %s", n)
	}

	if exact < suite.baseline {
		t.Errorf("%s regressed: %d exact, baseline is %d", suite.name, exact, suite.baseline)
	}
}
