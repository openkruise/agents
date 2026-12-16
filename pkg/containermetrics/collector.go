/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package containermetrics

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/go-logr/logr"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/procfs"
)

// Container request and limit metrics read these Downward API environment
// variables. Deployment manifests and Helm charts must populate them with
// resourceFieldRef for the container running this process:
//   - CONTAINER_CPU_REQUEST_MILLICORES / CONTAINER_CPU_LIMIT_MILLICORES:
//     resources.requests.cpu / resources.limits.cpu with divisor 1m.
//   - CONTAINER_MEMORY_REQUEST_BYTES / CONTAINER_MEMORY_LIMIT_BYTES:
//     resources.requests.memory / resources.limits.memory with divisor 1.
//
// Declare a request variable only when the container request is configured.
// Declare a limit variable only when the container limit is configured and
// nonzero. For unset or zero container limits, the Downward API can report the
// Pod-level limit or the node's allocatable capacity.
//
// These variables reflect container startup values. An in-place Pod resize
// updates them only if the container restarts.
const (
	envCPURequestMillicores = "CONTAINER_CPU_REQUEST_MILLICORES"
	envCPULimitMillicores   = "CONTAINER_CPU_LIMIT_MILLICORES"
	envMemoryRequestBytes   = "CONTAINER_MEMORY_REQUEST_BYTES"
	envMemoryLimitBytes     = "CONTAINER_MEMORY_LIMIT_BYTES"
)

var (
	cpuUsage = prometheus.NewDesc("agents_container_cpu_usage_seconds_total",
		"Cumulative CPU time consumed by this container in seconds.", nil, nil)
	memoryWorkingSet = prometheus.NewDesc("agents_container_memory_working_set_bytes",
		"Memory usage of this container minus inactive file memory, in bytes.", nil, nil)
	memoryRSS = prometheus.NewDesc("agents_container_memory_rss_bytes",
		"Resident memory (RSS) accounted to this container cgroup in bytes.", nil, nil)
	cpuRequest = prometheus.NewDesc("agents_container_cpu_request_cores",
		"CPU request configured at container startup, in cores.", nil, nil)
	cpuLimit = prometheus.NewDesc("agents_container_cpu_limit_cores",
		"CPU limit configured at container startup, in cores.", nil, nil)
	memoryRequest = prometheus.NewDesc("agents_container_memory_request_bytes",
		"Memory request configured at container startup, in bytes.", nil, nil)
	memoryLimit = prometheus.NewDesc("agents_container_memory_limit_bytes",
		"Memory limit configured at container startup, in bytes.", nil, nil)
)

type collector struct {
	procRoot        string
	pid             int
	log             logr.Logger
	resourceMetrics []prometheus.Metric
}

// NewCollector reports resource usage for the current process's container cgroup
// and configured requests and limits read from the documented environment variables.
func NewCollector(log logr.Logger) prometheus.Collector {
	return &collector{
		procRoot:        procfs.DefaultMountPoint,
		pid:             os.Getpid(),
		log:             log,
		resourceMetrics: configuredResourceMetrics(os.LookupEnv, log),
	}
}

func (*collector) Describe(ch chan<- *prometheus.Desc) {
	ch <- cpuUsage
	ch <- memoryWorkingSet
	ch <- memoryRSS
	ch <- cpuRequest
	ch <- cpuLimit
	ch <- memoryRequest
	ch <- memoryLimit
}

func (c *collector) Collect(ch chan<- prometheus.Metric) {
	for _, metric := range c.resourceMetrics {
		ch <- metric
	}
	proc, err := procfs.NewFS(c.procRoot)
	if err != nil {
		c.log.V(1).Info("Cannot read procfs", "error", err)
		return
	}
	process, err := proc.Proc(c.pid)
	if err != nil {
		c.log.V(1).Info("Cannot locate process in procfs", "error", err)
		return
	}
	groups, err := process.Cgroups()
	if err != nil {
		c.log.V(1).Info("Cannot read process cgroup memberships", "error", err)
		return
	}
	mounts, err := process.MountInfo()
	if err != nil {
		c.log.V(1).Info("Cannot read process mounts", "error", err)
		return
	}
	if directory, version, err := cgroupDirectory(groups, mounts, "cpuacct"); err == nil {
		c.collectCPU(ch, directory, version)
	} else {
		c.log.V(1).Info("Cannot locate CPU cgroup", "error", err)
	}
	if directory, version, err := cgroupDirectory(groups, mounts, "memory"); err == nil {
		c.collectMemory(ch, directory, version)
	} else {
		c.log.V(1).Info("Cannot locate memory cgroup", "error", err)
	}
}

func (c *collector) collectCPU(ch chan<- prometheus.Metric, directory, version string) {
	var seconds float64
	if version == cgroupV1 {
		nanoseconds, err := readUint(filepath.Join(directory, "cpuacct.usage"))
		if err != nil {
			c.log.V(1).Info("Cannot read container CPU usage", "error", err)
			return
		}
		seconds = float64(nanoseconds) / 1e9
	} else {
		stats, err := readStats(filepath.Join(directory, "cpu.stat"))
		if err != nil {
			c.log.V(1).Info("Cannot read container CPU statistics", "error", err)
			return
		}
		microseconds, err := statValue(stats, "usage_usec")
		if err != nil {
			c.log.V(1).Info("Cannot read container CPU usage", "error", err)
			return
		}
		seconds = float64(microseconds) / 1e6
	}
	ch <- prometheus.MustNewConstMetric(cpuUsage, prometheus.CounterValue, seconds)
}

func (c *collector) collectMemory(ch chan<- prometheus.Metric, directory, version string) {
	usageFile, inactiveFileKey, rssKey := "memory.current", "inactive_file", "anon"
	if version == cgroupV1 {
		usageFile, inactiveFileKey, rssKey = "memory.usage_in_bytes", "total_inactive_file", "total_rss"
	}
	stats, err := readStats(filepath.Join(directory, "memory.stat"))
	if err != nil {
		c.log.V(1).Info("Cannot read container memory statistics", "error", err)
		return
	}
	if rss, err := statValue(stats, rssKey); err == nil {
		ch <- prometheus.MustNewConstMetric(memoryRSS, prometheus.GaugeValue, float64(rss))
	} else {
		c.log.V(1).Info("Cannot read container RSS", "error", err)
	}
	inactive, err := statValue(stats, inactiveFileKey)
	if err != nil {
		c.log.V(1).Info("Cannot read container inactive file memory", "error", err)
		return
	}
	usage, err := readUint(filepath.Join(directory, usageFile))
	if err != nil {
		c.log.V(1).Info("Cannot read container memory usage", "error", err)
		return
	}
	workingSet := usage - min(usage, inactive)
	ch <- prometheus.MustNewConstMetric(memoryWorkingSet, prometheus.GaugeValue, float64(workingSet))
}

func configuredResourceMetrics(lookupEnv func(string) (string, bool), log logr.Logger) []prometheus.Metric {
	specs := []struct {
		env   string
		desc  *prometheus.Desc
		scale float64
	}{
		{envCPURequestMillicores, cpuRequest, 1.0 / 1000.0},
		{envCPULimitMillicores, cpuLimit, 1.0 / 1000.0},
		{envMemoryRequestBytes, memoryRequest, 1},
		{envMemoryLimitBytes, memoryLimit, 1},
	}
	var metrics []prometheus.Metric
	for _, spec := range specs {
		raw, ok := lookupEnv(spec.env)
		raw = strings.TrimSpace(raw)
		if !ok || raw == "" {
			continue
		}
		value, err := strconv.ParseUint(raw, 10, 64)
		if err != nil {
			log.V(1).Info("Ignoring invalid container resource metric environment variable",
				"env", spec.env, "value", raw, "error", err)
			continue
		}
		metrics = append(metrics, prometheus.MustNewConstMetric(spec.desc, prometheus.GaugeValue, float64(value)*spec.scale))
	}
	return metrics
}
