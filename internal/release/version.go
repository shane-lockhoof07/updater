package release

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// Version is v1.2.3 or v1.2.3-rc.1.
type Version struct {
	n   [3]int
	pre string
}

var versionRE = regexp.MustCompile(`^v(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})(?:-([0-9A-Za-z.]{1,40}))?$`)

func ParseVersion(s string) (Version, bool) {
	m := versionRE.FindStringSubmatch(s)
	if m == nil {
		return Version{}, false
	}
	var v Version
	for i := range v.n {
		v.n[i], _ = strconv.Atoi(m[i+1])
	}
	v.pre = m[4]
	return v, true
}

func (v Version) Pre() bool { return v.pre != "" }

func (v Version) String() string {
	s := fmt.Sprintf("v%d.%d.%d", v.n[0], v.n[1], v.n[2])
	if v.pre != "" {
		s += "-" + v.pre
	}
	return s
}

// Less: a pre-release comes before its release.
func (v Version) Less(w Version) bool {
	for i := range v.n {
		if v.n[i] != w.n[i] {
			return v.n[i] < w.n[i]
		}
	}
	switch {
	case v.pre == w.pre, v.pre == "":
		return false
	case w.pre == "":
		return true
	}
	return lessPre(v.pre, w.pre)
}

func lessPre(a, b string) bool {
	x, y := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < len(x) && i < len(y); i++ {
		if x[i] == y[i] {
			continue
		}
		m, e1 := strconv.Atoi(x[i])
		n, e2 := strconv.Atoi(y[i])
		switch {
		case e1 == nil && e2 == nil:
			return m < n
		case e1 == nil:
			return true
		case e2 == nil:
			return false
		}
		return x[i] < y[i]
	}
	return len(x) < len(y)
}

// Image is a container image reference, taken apart.
type Image struct{ Repo, Tag, Digest string }

func ParseImage(s string) Image {
	var i Image
	s, i.Digest, _ = strings.Cut(s, "@")
	i.Repo = s
	if c := strings.LastIndexByte(s, ':'); c > strings.LastIndexByte(s, '/') {
		i.Repo, i.Tag = s[:c], s[c+1:]
	}
	return i
}

func (i Image) String() string {
	s := i.Repo
	if i.Tag != "" {
		s += ":" + i.Tag
	}
	if i.Digest != "" {
		s += "@" + i.Digest
	}
	return s
}

var digestRE = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

func ValidDigest(s string) bool { return digestRE.MatchString(s) }
