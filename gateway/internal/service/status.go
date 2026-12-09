package service

import (
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strings"

	"agent-platform/gateway/internal/kube"
)

// Statuses (docs/deploy-api.md, "Service object").
const (
	StatusPending     = "pending"
	StatusProgressing = "progressing"
	StatusReady       = "ready"
	StatusFailed      = "failed"
	StatusSleeping    = "sleeping"
)

// Observed is what the gateway read from the cluster for one service.
type Observed struct {
	Release    *kube.HelmRelease
	Deployment *kube.Deployment
	Pods       []kube.Pod
	Events     []kube.Event // namespace events; Derive picks the relevant ones
}

// maxMessage bounds the message; it carries text from the cluster, which
// partly comes from the service itself.
const maxMessage = 1000

// Derive computes status and message for the service name whose desired
// spec is want.
func Derive(name string, want Spec, o Observed) (status, message string) {
	st, msg := derive(name, want, o)
	if len(msg) > maxMessage {
		msg = strings.ToValidUTF8(msg[:maxMessage], "") + "..."
	}
	return st, msg
}

func derive(name string, want Spec, o Observed) (string, string) {
	hr := o.Release
	if hr == nil {
		return StatusPending, "waiting for Flux to apply the release"
	}
	if !valuesMatch(name, want, hr.Values) {
		return StatusPending, "waiting for Flux to apply the latest change"
	}
	lastEvent := relevantEvent(name, o)

	// Failures the pods show, whatever Helm thinks yet: these are why a
	// release later times out, and they say more than the timeout does.
	if st, msg, ok := podFailure(want.Image, o.Pods, lastEvent); ok {
		return st, msg
	}
	if d := o.Deployment; d != nil {
		if c := kube.FindCondition(d.Conditions, "ReplicaFailure"); c != nil && c.Status == "True" {
			if strings.Contains(c.Message, "exceeded quota") {
				return StatusFailed, "quota exceeded: " + c.Message
			}
			return StatusFailed, "cannot create pods: " + c.Message
		}
	}
	if ev := quotaEvent(name, o); ev != "" {
		return StatusFailed, "quota exceeded: " + ev
	}

	ready := kube.FindCondition(hr.Conditions, "Ready")
	reconciling := kube.FindCondition(hr.Conditions, "Reconciling")
	stalled := kube.FindCondition(hr.Conditions, "Stalled")
	switch {
	case hr.ObservedGeneration < hr.Generation:
		return StatusProgressing, "Flux is applying the release"
	case ready == nil || ready.Status == "Unknown":
		return StatusProgressing, withEvent(condMessage("release in progress", ready), lastEvent)
	case ready.Status == "False":
		if reconciling != nil && reconciling.Status == "True" && (stalled == nil || stalled.Status != "True") &&
			!terminalReason(ready.Reason) {
			return StatusProgressing, withEvent(condMessage("release in progress", ready), lastEvent)
		}
		return StatusFailed, withEvent(condMessage("release failed", ready), lastEvent)
	}

	// The release is Ready: Helm applied it. Now the Deployment.
	d := o.Deployment
	if d == nil {
		return StatusProgressing, "waiting for the Deployment"
	}
	if d.Replicas == 0 {
		return StatusSleeping, "scaled to zero"
	}
	if d.ObservedGeneration < d.Generation || d.UpdatedReplicas < d.Replicas || d.AvailableReplicas < d.Replicas {
		msg := fmt.Sprintf("rollout in progress: %d of %d replicas updated, %d available", d.UpdatedReplicas, d.Replicas, d.AvailableReplicas)
		if u := unschedulable(o.Pods); u != "" {
			msg += "; " + u
		}
		return StatusProgressing, withEvent(msg, lastEvent)
	}
	return StatusReady, ""
}

func terminalReason(r string) bool {
	switch r {
	case "InstallFailed", "UpgradeFailed", "RollbackFailed", "UninstallFailed", "TestFailed", "RetriesExceeded":
		return true
	}
	return false
}

func condMessage(prefix string, c *kube.Condition) string {
	if c == nil {
		return prefix
	}
	s := prefix
	if c.Reason != "" {
		s += " (" + c.Reason + ")"
	}
	if c.Message != "" {
		s += ": " + c.Message
	}
	return s
}

func withEvent(msg, ev string) string {
	if ev == "" || strings.Contains(msg, ev) {
		return msg
	}
	return msg + "; last event: " + ev
}

// valuesMatch reports whether the release in the cluster carries the
// values the gateway last wrote: otherwise Flux has not applied the
// latest commit yet and the cluster's status is about an older spec.
func valuesMatch(name string, want Spec, got []byte) bool {
	if len(got) == 0 {
		return false
	}
	var v Values
	if err := json.Unmarshal(got, &v); err != nil {
		return false
	}
	return v.Name == name && reflect.DeepEqual(v.Spec.Normalize(), want.Normalize())
}

var pullReasons = map[string]bool{
	"ErrImagePull": true, "ImagePullBackOff": true, "InvalidImageName": true, "ErrImageNeverPull": true,
	"RegistryUnavailable": true,
}

var configReasons = map[string]bool{
	"CreateContainerConfigError": true, "CreateContainerError": true, "RunContainerError": true,
}

// podFailure looks for a broken pod running the desired image. Pods of an
// older spec are ignored: during a rollout they are on their way out.
func podFailure(image string, pods []kube.Pod, lastEvent string) (string, string, bool) {
	for _, p := range currentPods(image, pods) {
		for _, c := range p.Containers {
			w := c.Waiting
			if w == nil {
				continue
			}
			switch {
			case pullReasons[w.Reason]:
				return StatusFailed, withEvent(fmt.Sprintf("image cannot be pulled (%s): %s", w.Reason, w.Message), lastEvent), true
			case w.Reason == "CrashLoopBackOff":
				msg := fmt.Sprintf("crash loop: container %s restarted %d times", c.Name, c.RestartCount)
				if t := c.LastTerminated; t != nil {
					msg += fmt.Sprintf("; last exit: %s, code %d", t.Reason, t.ExitCode)
					if t.Message != "" {
						msg += ": " + strings.TrimSpace(t.Message)
					}
				}
				return StatusFailed, withEvent(msg, lastEvent), true
			case configReasons[w.Reason]:
				return StatusFailed, withEvent(fmt.Sprintf("container cannot start (%s): %s", w.Reason, w.Message), lastEvent), true
			}
		}
	}
	return "", "", false
}

func currentPods(image string, pods []kube.Pod) []kube.Pod {
	var out []kube.Pod
	for _, p := range pods {
		if p.Deleting {
			continue
		}
		if len(p.Images) == 0 || containsString(p.Images, image) {
			out = append(out, p)
		}
	}
	return out
}

func unschedulable(pods []kube.Pod) string {
	for _, p := range pods {
		if c := kube.FindCondition(p.Conditions, "PodScheduled"); c != nil && c.Status == "False" && c.Message != "" {
			return "pod cannot be scheduled: " + c.Message
		}
	}
	return ""
}

// relevantEvent returns the most recent Warning event about the service's
// release, Deployment, ReplicaSets or pods, as "Reason: message".
func relevantEvent(name string, o Observed) string {
	evs := serviceEvents(name, o)
	for i := len(evs) - 1; i >= 0; i-- {
		if evs[i].Type == "Warning" {
			return evs[i].Reason + ": " + evs[i].Message
		}
	}
	return ""
}

func quotaEvent(name string, o Observed) string {
	evs := serviceEvents(name, o)
	for i := len(evs) - 1; i >= 0; i-- {
		e := evs[i]
		if e.Type == "Warning" && e.Reason == "FailedCreate" && strings.Contains(e.Message, "exceeded quota") {
			return e.Message
		}
	}
	return ""
}

// serviceEvents returns the events about this service's objects, oldest
// first. ReplicaSets are <name>-<hash>, so "thing-two-<hash>" is not
// mistaken for one of thing's.
func serviceEvents(name string, o Observed) []kube.Event {
	pods := map[string]bool{}
	for _, p := range o.Pods {
		pods[p.Name] = true
	}
	var out []kube.Event
	for _, e := range o.Events {
		switch {
		case e.Name == name && (e.Kind == "HelmRelease" || e.Kind == "Deployment" || e.Kind == "Service" || e.Kind == "PersistentVolumeClaim"):
		case e.Kind == "Pod" && pods[e.Name]:
		case e.Kind == "ReplicaSet" && isReplicaSetOf(name, e.Name):
		case e.Kind == "PersistentVolumeClaim" && e.Name == VolumeClaimName(name):
		default:
			continue
		}
		out = append(out, e)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Last.Before(out[j].Last) })
	return out
}

func isReplicaSetOf(service, rs string) bool {
	hash, ok := strings.CutPrefix(rs, service+"-")
	return ok && hash != "" && !strings.Contains(hash, "-")
}

func containsString(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}
