package cgroup

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/kumabox/kumabox/internal/types"
)

type cpuPlacement struct {
	mu        sync.Mutex
	available string
	domains   cpuDomains
	assigned  map[string][]int
}

func cpuFile(path string) (string, error) {
	b, err := os.ReadFile(path) //nolint:gosec // kernel topology or managed cgroup controller
	return strings.TrimSpace(string(b)), err
}

type cpuDomains struct {
	cache [][]int
	numa  [][]int
}

func addToDomain(domains [][]int, keys map[string]int, key string, cpu int) [][]int {
	idx, ok := keys[key]
	if !ok {
		idx = len(domains)
		keys[key] = idx
		domains = append(domains, nil)
	}
	domains[idx] = append(domains[idx], cpu)
	return domains
}

// Discover cache sharing inside the effective fence. A missing cache
// hierarchy (e.g. a nested VM) falls back to NUMA, then one domain.
func cacheDomains(root, available string) (cpuDomains, error) {
	cpus, err := types.HostCPUs(available)
	if err != nil || len(cpus) == 0 {
		return cpuDomains{}, errors.Join(errors.New("no effective CPUs available"), err)
	}
	groups, nodesByName := make(map[string]int), make(map[string]int)
	var domains cpuDomains
	for _, cpu := range cpus {
		dir := filepath.Join(root, "cpu"+strconv.Itoa(cpu))
		nodes, err := filepath.Glob(filepath.Join(dir, "node[0-9]*"))
		if err != nil {
			return cpuDomains{}, err
		}
		node := ""
		if len(nodes) > 0 {
			node = filepath.Base(nodes[0])
		}
		best, shared := 0, ""
		caches, err := filepath.Glob(filepath.Join(dir, "cache", "index*"))
		if err != nil {
			return cpuDomains{}, err
		}
		for _, cache := range caches {
			kind, _ := cpuFile(filepath.Join(cache, "type"))
			if kind != "Unified" && kind != "Data" {
				continue
			}
			text, _ := cpuFile(filepath.Join(cache, "level"))
			level, _ := strconv.Atoi(text)
			if level > best && level >= 2 {
				list, e := cpuFile(filepath.Join(cache, "shared_cpu_list"))
				if e == nil && list != "" {
					best, shared = level, list
				}
			}
		}
		domains.cache = addToDomain(domains.cache, groups, node+"/"+shared, cpu)
		domains.numa = addToDomain(domains.numa, nodesByName, node, cpu)
	}
	return domains, nil
}

// Prefer a domain wide enough for the VM and minimize projected load
// per CPU. If none can fit the VM, span domains rather than shrinking it.
func chooseCPUs(domains cpuDomains, assigned map[string][]int, count int) []int {
	load := make(map[int]int)
	for _, set := range assigned {
		for _, cpu := range set {
			load[cpu]++
		}
	}
	chosen := leastLoadedDomain(domains.cache, load, count)
	if chosen == nil {
		chosen = leastLoadedDomain(domains.numa, load, count)
	}
	if chosen == nil {
		chosen = slices.Concat(domains.cache...)
	} else {
		chosen = slices.Clone(chosen)
	}
	slices.SortStableFunc(chosen, func(a, b int) int { return load[a] - load[b] })
	return chosen[:min(len(chosen), count)]
}

func leastLoadedDomain(domains [][]int, load map[int]int, count int) []int {
	var chosen []int
	best := 0
	for _, domain := range domains {
		if len(domain) < count {
			continue
		}
		sum := count
		for _, cpu := range domain {
			sum += load[cpu]
		}
		if chosen == nil || int64(sum)*int64(len(chosen)) < int64(best)*int64(len(domain)) {
			best, chosen = sum, domain
		}
	}
	return chosen
}

func (p *cpuPlacement) recover(parent string) error {
	entries, err := os.ReadDir(parent)
	if err != nil {
		return err
	}
	active := make(map[string][]int)
	for _, e := range entries {
		if !e.IsDir() || !strings.HasPrefix(e.Name(), "sandbox-") || !strings.HasSuffix(e.Name(), ".scope") {
			continue
		}
		dir := filepath.Join(parent, e.Name())
		value, err := cpuFile(filepath.Join(dir, "cpuset.cpus"))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if value == "" {
			continue
		}
		active[dir], err = types.HostCPUs(value)
		if err != nil {
			return err
		}
	}
	p.assigned = active
	return nil
}

func (p *cpuPlacement) assign(parent, dir string, limits Limits, apply func(string, string, string) error) error {
	requested := limits.CPUPolicy.CPUSet
	if requested == "" {
		if err := apply(parent, dir, ""); err != nil {
			return err
		}
		p.release(dir)
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.assigned == nil {
		if err := p.recover(parent); err != nil {
			return fmt.Errorf("recover CPU placement: %w", err)
		}
	}
	var cpus []int
	if requested == "auto" {
		available, err := cpuFile(filepath.Join(parent, "cpuset.cpus.effective"))
		if err != nil {
			return err
		}
		if available != p.available || len(p.domains.cache) == 0 {
			domains, err := cacheDomains("/sys/devices/system/cpu", available)
			if err != nil {
				return err
			}
			p.domains, p.available = domains, available
		}
		delete(p.assigned, dir)
		cpus = chooseCPUs(p.domains, p.assigned, int(limits.CPUs))
		slices.Sort(cpus)
		parts := make([]string, len(cpus))
		for i, c := range cpus {
			parts[i] = strconv.Itoa(c)
		}
		requested = strings.Join(parts, ",")
	} else {
		var err error
		cpus, err = types.HostCPUs(requested)
		if err != nil {
			return err
		}
	}
	if err := apply(parent, dir, requested); err != nil {
		return err
	}
	p.assigned[dir] = cpus
	return nil
}

func (p *cpuPlacement) release(dir string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.assigned, dir)
}
