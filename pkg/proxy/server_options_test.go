package proxy

import (
	"strings"
	"testing"
)

func TestContainerInfoK8sName(t *testing.T) {
	info := &ContainerInfo{
		Namespace: "default",
		PodName:   "nginx-deployment-7fb96c846b-abcde",
		Container: "nginx",
	}

	t.Run("short name unchanged", func(t *testing.T) {
		got := info.K8sName("prod-k8s")
		want := "prod-k8s(default_nginx-deployment-7fb96c846b-abcde_nginx)"
		if got != want {
			t.Fatalf("K8sName() = %q, want %q", got, want)
		}
		if len([]rune(got)) > maxK8sNameLen {
			t.Fatalf("rune len = %d, want <= %d", len([]rune(got)), maxK8sNameLen)
		}
	})

	t.Run("normal truncation preserves asset name and container edges", func(t *testing.T) {
		name := strings.Repeat("k", 100)
		got := info.K8sName(name)
		if !strings.HasPrefix(got, name+"(") || !strings.HasSuffix(got, ")") {
			t.Fatalf("K8sName() = %q, expected prefix %q and closing ')'", got, name+"(")
		}
		if !strings.Contains(got, k8sEllipsis) {
			t.Fatalf("K8sName() = %q, expected ellipsis", got)
		}
		if runeLen := len([]rune(got)); runeLen > maxK8sNameLen {
			t.Fatalf("rune len = %d, want <= %d", runeLen, maxK8sNameLen)
		}
	})

	t.Run("boundary and long asset names never panic or exceed 128 runes", func(t *testing.T) {
		containers := []*ContainerInfo{
			info,
			{Namespace: "a", PodName: "b", Container: "c"},
			{},
			{
				Namespace: strings.Repeat("命", 30),
				PodName:   strings.Repeat("容", 40),
				Container: strings.Repeat("器", 30),
			},
		}

		for _, c := range containers {
			for _, nameLen := range []int{120, 121, 122, 123, 124, 125, 126, 127, 128, 150} {
				for _, ch := range []string{"a", "中"} {
					name := strings.Repeat(ch, nameLen)
					got := c.K8sName(name)
					if runeLen := len([]rune(got)); runeLen > maxK8sNameLen {
						t.Fatalf("K8sName(len=%d, ch=%q) rune len = %d, want <= %d (got %q)",
							nameLen, ch, runeLen, maxK8sNameLen, got)
					}
					full := name + "(" + c.String() + ")"
					if len([]rune(full)) > maxK8sNameLen {
						if !strings.Contains(got, k8sEllipsis) {
							t.Fatalf("K8sName(len=%d, ch=%q) = %q, expected ellipsis", nameLen, ch, got)
						}
						if !strings.HasSuffix(got, ")") {
							t.Fatalf("K8sName(len=%d, ch=%q) = %q, expected closing ')'", nameLen, ch, got)
						}
					}
				}
			}
		}
	})
}
