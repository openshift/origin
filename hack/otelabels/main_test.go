package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRewriteFile(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "tags in containers and specs",
			in: `package x

import g "github.com/onsi/ginkgo/v2"

var _ = g.Describe("[sig-node][Feature:Foo] things", func() {
	g.It("work [Serial][Suite:openshift/conformance/serial]", func() {})
	g.It("plain", func() {})
})
`,
			want: `package x

import g "github.com/onsi/ginkgo/v2"

var _ = g.Describe("[sig-node][Feature:Foo] things", g.Label("Feature:Foo", "sig-node"), func() {
	g.It("work [Serial][Suite:openshift/conformance/serial]", g.Label("Serial"), g.Serial, func() {})
	g.It("plain", func() {})
})
`,
		},
		{
			name: "extends an existing Label call, keeps an existing Serial, dot import",
			in: `package x

import . "github.com/onsi/ginkgo/v2"

var _ = Describe("[sig-node][Serial][Slow] things", Serial, Label("NodeResource"), func() {})
`,
			want: `package x

import . "github.com/onsi/ginkgo/v2"

var _ = Describe("[sig-node][Serial][Slow] things", Serial, Label("NodeResource", "Serial", "Slow", "sig-node"), func() {})
`,
		},
		{
			name: "package constants, concatenation and Sprintf with runtime tags",
			in: `package x

import (
	"fmt"

	"github.com/onsi/ginkgo/v2"
)

const tags = "[sig-network][apigroup:config.openshift.io]"

var _ = ginkgo.Describe(tags+" BGP", func() {
	ginkgo.It(fmt.Sprintf("for %s [apigroup:%s][Late]", "a", "b"), func() {})
})
`,
			want: `package x

import (
	"fmt"

	"github.com/onsi/ginkgo/v2"
)

const tags = "[sig-network][apigroup:config.openshift.io]"

var _ = ginkgo.Describe(tags+" BGP", ginkgo.Label("apigroup:config.openshift.io", "sig-network"), func() {
	ginkgo.It(fmt.Sprintf("for %s [apigroup:%s][Late]", "a", "b"), ginkgo.Label("Late"), func() {})
})
`,
		},
		{
			name: "already conforming",
			in: `package x

import g "github.com/onsi/ginkgo/v2"

var _ = g.Describe("[sig-node] things", g.Label("sig-node"), func() {})
`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			constsByDir = map[string]map[string]string{}
			path := filepath.Join(t.TempDir(), "x.go")
			if err := os.WriteFile(path, []byte(tt.in), 0o644); err != nil {
				t.Fatal(err)
			}
			changed, err := rewriteFile(path, false)
			if err != nil {
				t.Fatal(err)
			}
			want := tt.want
			if want == "" {
				want = tt.in
			}
			if changed != (tt.want != "") {
				t.Errorf("changed = %v", changed)
			}
			got, _ := os.ReadFile(path)
			if string(got) != want {
				t.Errorf("got:\n%s\nwant:\n%s", got, want)
			}
		})
	}
}
