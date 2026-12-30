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

// Package producer holds what every HealthCheck producer (ResourceHealthCheck,
// PrometheusAlertCheck, DatadogIncidentCheck) shares: the generated HealthCheck
// takes the producer's own labels and annotations.
package producer

import "strings"

// bookkeepingPrefixes are annotation and label keys written by tooling that applied
// the producer, not by its author; they are not the producer's metadata.
var bookkeepingPrefixes = []string{
	"kubectl.kubernetes.io/",
	"kustomize.toolkit.fluxcd.io/",
	"helm.toolkit.fluxcd.io/",
	"meta.helm.sh/",
	"argocd.argoproj.io/",
}

// bookkeepingKeys are exact keys: the tool that applied the object says so.
var bookkeepingKeys = map[string]bool{"app.kubernetes.io/managed-by": true}

// Bookkeeping reports whether key is kubectl or flux bookkeeping.
func Bookkeeping(key string) bool {
	if bookkeepingKeys[key] {
		return true
	}
	for _, p := range bookkeepingPrefixes {
		if strings.HasPrefix(key, p) {
			return true
		}
	}
	return false
}

// Metadata returns copies of the labels and annotations a generated HealthCheck
// takes from its producer, without bookkeeping keys. Never nil maps.
func Metadata(labels, annotations map[string]string) (map[string]string, map[string]string) {
	l := map[string]string{}
	for k, v := range labels {
		if !Bookkeeping(k) {
			l[k] = v
		}
	}
	a := map[string]string{}
	for k, v := range annotations {
		if !Bookkeeping(k) {
			a[k] = v
		}
	}
	return l, a
}
