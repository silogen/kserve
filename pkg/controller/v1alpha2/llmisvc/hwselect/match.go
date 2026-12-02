/*
Copyright 2026 The KServe Authors.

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

package hwselect

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/component-helpers/scheduling/corev1/nodeaffinity"
)

// NodeRequirement is one alternative from a config's requirements. A node
// matches when it carries the selector's labels, satisfies the expressions and
// has the resources, all at once. Resources are what one pod needs; a node that
// has them counts even if other pods use them now.
type NodeRequirement struct {
	NodeSelector map[string]string
	// MatchExpressions form one node affinity term.
	MatchExpressions []corev1.NodeSelectorRequirement
	Resources        corev1.ResourceList
}

// Fit is how a requirement fits the cluster.
type Fit string

const (
	// FitCompatible means at least one node shape matches.
	FitCompatible Fit = "Compatible"
	// FitNoMatchingNodes means no node shape matches, and the nodes publish
	// everything the requirement asks about.
	FitNoMatchingNodes Fit = "NoMatchingNodes"
	// FitHardwareUnknown means no node shape matches, and the nodes don't publish
	// a label or resource the requirement needs, or there are no nodes. Missing
	// data is never a match.
	FitHardwareUnknown Fit = "HardwareUnknown"
)

// Result is how one requirement fits the cluster's node shapes.
type Result struct {
	Fit Fit
	// Shapes indexes the shapes the requirement matches, in Matcher.Shapes order.
	Shapes []int
	// MissingLabels and MissingResources are what the requirement needs that no
	// node publishes. They explain a HardwareUnknown fit: whatever publishes them,
	// such as a GPU operator or device plugin, isn't installed.
	MissingLabels    []string
	MissingResources []corev1.ResourceName
}

// Matcher matches requirements against a fixed set of node shapes and caches
// the result per distinct requirement, which many configs share. Build a new
// Matcher when the nodes change. It is safe for concurrent use.
type Matcher struct {
	shapes             []Shape
	publishedLabels    map[string]bool
	publishedResources map[corev1.ResourceName]bool

	mu    sync.Mutex
	cache map[string]Result
}

// NewMatcher groups nodes into shapes for matching.
func NewMatcher(nodes []corev1.Node) *Matcher {
	m := &Matcher{
		shapes:             ShapesOf(nodes),
		publishedLabels:    map[string]bool{},
		publishedResources: map[corev1.ResourceName]bool{},
		cache:              map[string]Result{},
	}
	for _, shape := range m.shapes {
		for k := range shape.Labels {
			m.publishedLabels[k] = true
		}
		for name := range shape.Allocatable {
			m.publishedResources[name] = true
		}
	}
	return m
}

// Shapes returns the node shapes that Result.Shapes indexes.
func (m *Matcher) Shapes() []Shape {
	return m.shapes
}

// Match reports how req fits the node shapes. It returns an error for
// expressions the API server would reject on a pod.
func (m *Matcher) Match(req NodeRequirement) (Result, error) {
	key := requirementKey(req)
	m.mu.Lock()
	cached, ok := m.cache[key]
	m.mu.Unlock()
	if ok {
		return cached.clone(), nil
	}

	result, err := m.match(req)
	if err != nil {
		return Result{}, err
	}
	m.mu.Lock()
	m.cache[key] = result
	m.mu.Unlock()
	return result.clone(), nil
}

func (m *Matcher) match(req NodeRequirement) (Result, error) {
	var affinity *corev1.Affinity
	if len(req.MatchExpressions) > 0 {
		selector := &corev1.NodeSelector{NodeSelectorTerms: []corev1.NodeSelectorTerm{{MatchExpressions: req.MatchExpressions}}}
		if _, err := nodeaffinity.NewNodeSelector(selector); err != nil {
			return Result{}, fmt.Errorf("invalid matchExpressions: %w", err)
		}
		affinity = &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{RequiredDuringSchedulingIgnoredDuringExecution: selector}}
	}
	required := nodeaffinity.NewRequiredNodeAffinity(req.NodeSelector, affinity)

	result := Result{Fit: FitNoMatchingNodes}
	for i, shape := range m.shapes {
		node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Labels: shape.Labels}}
		// The expressions were validated above, so Match can't fail.
		if matches, _ := required.Match(node); matches && hasResources(shape.Allocatable, req.Resources) {
			result.Shapes = append(result.Shapes, i)
		}
	}
	if len(result.Shapes) > 0 {
		result.Fit = FitCompatible
		return result, nil
	}

	result.MissingLabels, result.MissingResources = m.missing(req)
	if len(m.shapes) == 0 || len(result.MissingLabels) > 0 || len(result.MissingResources) > 0 {
		result.Fit = FitHardwareUnknown
	}
	return result, nil
}

// missing lists the label keys and resources req needs that no node publishes.
// NotIn and DoesNotExist hold on nodes without the label, so their keys aren't
// needed.
func (m *Matcher) missing(req NodeRequirement) ([]string, []corev1.ResourceName) {
	labels := map[string]bool{}
	for k := range req.NodeSelector {
		if !m.publishedLabels[k] {
			labels[k] = true
		}
	}
	for _, expr := range req.MatchExpressions {
		switch expr.Operator {
		case corev1.NodeSelectorOpNotIn, corev1.NodeSelectorOpDoesNotExist:
			continue
		}
		if !m.publishedLabels[expr.Key] {
			labels[expr.Key] = true
		}
	}

	var resources []corev1.ResourceName
	for name, q := range req.Resources {
		if q.Sign() > 0 && !m.publishedResources[name] {
			resources = append(resources, name)
		}
	}
	slices.Sort(resources)

	missingLabels := make([]string, 0, len(labels))
	for k := range labels {
		missingLabels = append(missingLabels, k)
	}
	sort.Strings(missingLabels)
	if len(missingLabels) == 0 {
		missingLabels = nil
	}
	return missingLabels, resources
}

func hasResources(allocatable, requested corev1.ResourceList) bool {
	for name, q := range requested {
		if q.Sign() <= 0 {
			continue
		}
		available, ok := allocatable[name]
		if !ok || available.Cmp(q) < 0 {
			return false
		}
	}
	return true
}

func (r Result) clone() Result {
	r.Shapes = slices.Clone(r.Shapes)
	r.MissingLabels = slices.Clone(r.MissingLabels)
	r.MissingResources = slices.Clone(r.MissingResources)
	return r
}

func requirementKey(req NodeRequirement) string {
	var b strings.Builder
	for _, k := range sortedKeys(req.NodeSelector) {
		b.WriteString("s\x00" + k + "\x00" + req.NodeSelector[k] + "\x00")
	}
	for _, expr := range req.MatchExpressions {
		b.WriteString("e\x00" + expr.Key + "\x00" + string(expr.Operator) + "\x00" + strings.Join(expr.Values, "\x01") + "\x00")
	}
	b.WriteString("r\x00" + resourceListKey(req.Resources))
	return b.String()
}
