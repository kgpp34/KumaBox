package cgroup

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sync"
	"testing"

	"github.com/kumabox/kumabox/internal/types"
)

func TestCacheDomainsRespectFenceAndNUMA(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	for cpu := range 8 {
		dir := filepath.Join(root, fmt.Sprintf("cpu%d", cpu))
		if err := os.MkdirAll(filepath.Join(dir, fmt.Sprintf("node%d", cpu/4)), 0o750); err != nil {
			t.Fatal(err)
		}
		for _, level := range []int{3, 2} {
			cache := filepath.Join(dir, "cache", fmt.Sprintf("index%d", level))
			if err := os.MkdirAll(cache, 0o750); err != nil {
				t.Fatal(err)
			}
			list := "0-7"
			if level == 2 {
				list = fmt.Sprint(cpu)
			}
			for name, content := range map[string]string{"shared_cpu_list": list, "type": "Unified", "level": fmt.Sprint(level)} {
				if err := os.WriteFile(filepath.Join(cache, name), []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	groups, err := cacheDomains(root, "1-2,4-6")
	if err != nil || !reflect.DeepEqual(groups.cache, [][]int{{1, 2}, {4, 5, 6}}) {
		t.Fatalf("domains %v %v", groups, err)
	}
	if cpus := chooseCPUs(groups, map[string][]int{"one": {4, 5, 6}, "two": {4, 5}}, 2); !slices.Equal(cpus, []int{1, 2}) {
		t.Fatal(cpus)
	}
	if cpus := chooseCPUs(groups, nil, 4); len(cpus) != 4 {
		t.Fatal(cpus)
	}
	split := cpuDomains{cache: [][]int{{0, 1}, {2, 3}, {4, 5}, {6, 7}}, numa: [][]int{{0, 1, 4, 5}, {2, 3, 6, 7}}}
	if cpus := chooseCPUs(split, nil, 3); !slices.Equal(cpus, []int{0, 1, 4}) {
		t.Fatalf("spanned NUMA nodes despite available local CPUs: %v", cpus)
	}
	if _, err := types.HostCPUs("0-4294967295"); err == nil {
		t.Fatal("unbounded CPU set accepted")
	}
}

func TestPlacementReservesConcurrentLaunches(t *testing.T) {
	t.Parallel()
	parent := t.TempDir()
	if err := os.WriteFile(filepath.Join(parent, "cpuset.cpus.effective"), []byte("0-3"), 0o600); err != nil {
		t.Fatal(err)
	}
	manager := &Manager{parent: parent}
	p := &manager.placement
	p.available, p.domains.cache = "0-3", [][]int{{0, 1}, {2, 3}}
	limits := Limits{CPUs: 2, CPUPolicy: types.CPUPolicy{CPUSet: "auto"}}
	var wg sync.WaitGroup
	results := make(chan string, 2)
	for _, dir := range []string{"a", "b"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := p.assign(manager.parent, dir, limits, func(_, _, s string) error { results <- s; return nil }); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	close(results)
	var got []string
	for s := range results {
		got = append(got, s)
	}
	slices.Sort(got)
	if !slices.Equal(got, []string{"0,1", "2,3"}) {
		t.Fatal(got)
	}
	p.release("a")
	p.release("b")
	if err := p.assign(manager.parent, "c", limits, func(_, _, s string) error {
		if s != "0,1" {
			t.Fatal(s)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
