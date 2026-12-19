package kubernetes

import (
	"context"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/Loomux/server/plugins/protocol"
	"github.com/Loomux/server/plugins/rpc"
)

// The targets.* group (design §1.9, §8): create = Secret, PVC, Pod
// (get-or-create each); stop = delete the Pod; start = make it again;
// recreate = delete and make it with the new spec; destroy = delete all
// three, each tolerating 404. The Secret is the machine's record: while
// it exists the machine exists, stopped when its pod is gone.

func (p *Plugin) DescribeTargets(ctx context.Context) (protocol.TargetsInfo, error) {
	cfg, client, host, err := p.state()
	if err != nil {
		return protocol.TargetsInfo{}, err
	}
	secrets, err := p.listSecrets(ctx, client, cfg, host.InstanceID)
	if err != nil {
		return protocol.TargetsInfo{}, err
	}
	egress := []string{protocol.EgressInternet}
	if state, _ := p.confinement(ctx, cfg, client, host.InstanceID, 0); state == enforcementEnforced {
		egress = append(egress, protocol.EgressNone)
	}
	if len(cfg.TrustedMachines) > 0 {
		// Last, so nothing takes it for the default (LOOM-226); create
		// makes it only for the names trusted_machines lists.
		egress = append(egress, protocol.EgressTrusted)
	}
	return protocol.TargetsInfo{
		Sizes:             cfg.Sizes,
		PersistentDefault: true,
		EgressOptions:     egress,
		Image:             cfg.AgentImage,
		MaxEnvironments:   cfg.MaxEnvironments,
		Environments:      len(secrets),
		AddressTemplate:   cfg.addressTemplate(),
		SSHProxy:          protocol.SSHProxyNone,
		User:              "agent",
		Port:              sshPort,
	}, nil
}

// DescribeTargetsFor is DescribeTargets for a machine named name
// (sdk.NamedDescriber, LOOM-216): trusted is offered only when
// trusted_machines lists the name, as create would allow it.
func (p *Plugin) DescribeTargetsFor(ctx context.Context, name string) (protocol.TargetsInfo, error) {
	info, err := p.DescribeTargets(ctx)
	if err != nil {
		return info, err
	}
	cfg, _, _, err := p.state()
	if err != nil {
		return protocol.TargetsInfo{}, err
	}
	if !cfg.trusted(name) {
		info.EgressOptions = slices.DeleteFunc(info.EgressOptions, func(e string) bool { return e == protocol.EgressTrusted })
	}
	return info, nil
}

func (p *Plugin) CreateTarget(ctx context.Context, spec protocol.EnvironmentSpec) (protocol.Environment, error) {
	cfg, client, host, err := p.state()
	if err != nil {
		return protocol.Environment{}, err
	}
	if err := validateSpec(spec, cfg, host); err != nil {
		return protocol.Environment{}, err
	}
	if err := p.requireNone(ctx, cfg, client, host.InstanceID, spec); err != nil {
		return protocol.Environment{}, err
	}
	size, _ := cfg.size(spec.Size)
	instance := host.InstanceID
	secrets := client.CoreV1().Secrets(cfg.Namespace)
	sec, err := secrets.Get(ctx, secretName(spec.ID), metav1.GetOptions{})
	switch {
	case kerrors.IsNotFound(err):
		if sec, err = p.createRecord(ctx, client, cfg, spec, instance); err != nil {
			return protocol.Environment{}, err
		}
	case err != nil:
		return protocol.Environment{}, unavailable(err)
	case sec.Labels[protocol.LabelInstance] != instance:
		return protocol.Environment{}, invalidParams("id %s belongs to another Loomux instance", spec.ID)
	}
	if err := p.replaceStalePod(ctx, client, cfg, spec, size, instance); err != nil {
		return protocol.Environment{}, err
	}
	if spec.Persistent {
		pvcs := client.CoreV1().PersistentVolumeClaims(cfg.Namespace)
		if _, err := pvcs.Get(ctx, pvcName(spec.ID), metav1.GetOptions{}); kerrors.IsNotFound(err) {
			if _, err := pvcs.Create(ctx, pvcFor(spec, size, cfg, instance), metav1.CreateOptions{}); err != nil && !kerrors.IsAlreadyExists(err) {
				return protocol.Environment{}, unavailable(err)
			}
		} else if err != nil {
			return protocol.Environment{}, unavailable(err)
		}
	}
	pod, err := p.ensurePod(ctx, client, cfg, spec, size, instance)
	if err != nil {
		return protocol.Environment{}, err
	}
	return p.environment(ctx, pod, spec, cfg, client, instance, sec), nil
}

// replaceStalePod deletes a pod a create finds that isn't what spec
// asks for: one left by a machine whose Secret was deleted by hand
// (the create has just made the record again, or made it before a
// crash cut this short; the check runs on every create, so it is
// repeated). ensurePod would keep it, so a create that stands in for a
// recreate (the host's Retry on a machine in error, LOOM-348) would
// leave the old image and size running. A pod that matches is kept,
// and one already going is left to ensurePod, which waits it out.
// Another Loomux instance's pod is refused, never deleted, and the
// delete is for this pod only (its UID), not one made since.
func (p *Plugin) replaceStalePod(ctx context.Context, client kubernetes.Interface, cfg Config, spec protocol.EnvironmentSpec, size protocol.Size, instance string) error {
	pods := client.CoreV1().Pods(cfg.Namespace)
	pod, err := pods.Get(ctx, podName(spec.ID), metav1.GetOptions{})
	switch {
	case kerrors.IsNotFound(err):
		return nil
	case err != nil:
		return unavailable(err)
	case pod.Labels[labelManagedBy] != managedBy || pod.Labels[protocol.LabelInstance] != instance:
		return invalidParams("pod %s belongs to another Loomux instance", pod.Name)
	case pod.DeletionTimestamp != nil || podMatches(pod, podFor(spec, size, cfg, instance)):
		return nil
	}
	uid := pod.UID
	err = pods.Delete(ctx, pod.Name, metav1.DeleteOptions{GracePeriodSeconds: ptr(int64(5)), Preconditions: &metav1.Preconditions{UID: &uid}})
	if err != nil && !kerrors.IsNotFound(err) && !kerrors.IsConflict(err) {
		return unavailable(err)
	}
	p.unwatch(cfg, podName(spec.ID))
	return nil
}

// podMatches reports whether have runs what want would, by what the
// spec decides: the agent's image, its CPU and memory, its disk (the
// ephemeral-storage limit), whether its data is a claim (persistent),
// and its egress. Fields admission may fill in (a LimitRange's
// defaults) are left out, so a pod that matches isn't made again for
// them.
func podMatches(have, want *corev1.Pod) bool {
	if len(have.Spec.Containers) == 0 || len(have.Spec.Volumes) == 0 {
		return false
	}
	hc, wc := have.Spec.Containers[0], want.Spec.Containers[0]
	same := func(h, w corev1.ResourceList, names ...corev1.ResourceName) bool {
		for _, name := range names {
			hq, wq := h[name], w[name]
			if hq.Cmp(wq) != 0 {
				return false
			}
		}
		return true
	}
	return hc.Image == wc.Image &&
		same(hc.Resources.Requests, wc.Resources.Requests, corev1.ResourceCPU, corev1.ResourceMemory) &&
		same(hc.Resources.Limits, wc.Resources.Limits, corev1.ResourceCPU, corev1.ResourceMemory, corev1.ResourceEphemeralStorage) &&
		(have.Spec.Volumes[0].PersistentVolumeClaim != nil) == (want.Spec.Volumes[0].PersistentVolumeClaim != nil) &&
		have.Labels[labelEgress] == want.Labels[labelEgress]
}

// createRecord makes a new machine's Secret, its record, if the quota
// has room. Creates are serialized from the count to the Secret, so two
// at once can't both take the last place; two plugin processes (a
// rollout's overlap) still could. The host's admission is what holds
// the limit across processes (LOOM-244): it inserts the machine's row,
// counted atomically, before asking for it; this count also sees
// machines the host has no row for (kept ones, orphans).
func (p *Plugin) createRecord(ctx context.Context, client kubernetes.Interface, cfg Config, spec protocol.EnvironmentSpec, instance string) (*corev1.Secret, error) {
	p.createMu.Lock()
	defer p.createMu.Unlock()
	existing, err := p.listSecrets(ctx, client, cfg, instance)
	if err != nil {
		return nil, err
	}
	if len(existing) >= cfg.MaxEnvironments {
		return nil, &rpc.Error{Code: rpc.CodeQuota, Message: "this plugin already has its " + itoa(cfg.MaxEnvironments) + " machines"}
	}
	secrets := client.CoreV1().Secrets(cfg.Namespace)
	sec, err := secrets.Create(ctx, secretFor(spec, instance, p.Now()), metav1.CreateOptions{})
	if kerrors.IsAlreadyExists(err) {
		sec, err = secrets.Get(ctx, secretName(spec.ID), metav1.GetOptions{})
	}
	if err != nil {
		return nil, unavailable(err)
	}
	return sec, nil
}

// requireNone refuses to make a pod labelled egress "none" unless that
// holds now (LOOM-201): the policies as read now, and a canary's
// "enforced" at most verdictTTL old (with none, the canary is run and
// waited for). The label confines nothing by itself. It is asked before
// anything is made; ensurePod reads the policies once more, last.
func (p *Plugin) requireNone(ctx context.Context, cfg Config, client kubernetes.Interface, instance string, spec protocol.EnvironmentSpec) error {
	if spec.Egress != protocol.EgressNone {
		return nil
	}
	return noneRefused(p.confinement(ctx, cfg, client, instance, p.CanaryWait))
}

// noneRefused is the error for a "none" pod the verdict doesn't allow.
func noneRefused(state enforcementState, detail string) error {
	switch state {
	case enforcementEnforced:
		return nil
	case enforcementPending:
		return &rpc.Error{Code: rpc.CodeUnavailable, Message: "egress none: the network-isolation check is still running; try again shortly"}
	default:
		return invalidParams("egress none can't be confined now (%s); use egress internet, or fix the cluster and check the plugin again", detail)
	}
}

// ensurePod is the machine's pod, made if it isn't there. One that is
// still terminating (a stop or recreate moments ago) is waited for. A
// "none" pod's policies are read last here, just before it is made,
// and a canary that got out since requireNone (on a node, or the
// check's) refuses it too: a policy added after that applies to it, and
// only the next check sees it.
func (p *Plugin) ensurePod(ctx context.Context, client kubernetes.Interface, cfg Config, spec protocol.EnvironmentSpec, size protocol.Size, instance string) (*corev1.Pod, error) {
	pods := client.CoreV1().Pods(cfg.Namespace)
	name := podName(spec.ID)
	for attempt := 0; ; attempt++ {
		pod, err := pods.Get(ctx, name, metav1.GetOptions{})
		switch {
		case err == nil && pod.DeletionTimestamp == nil:
			return pod, nil
		case err == nil:
			if err := p.waitGone(ctx, pods, name); err != nil {
				return nil, err
			}
		case !kerrors.IsNotFound(err):
			return nil, unavailable(err)
		}
		if spec.Egress == protocol.EgressNone {
			if err := noneRefused(p.readPolicies(ctx, cfg, client, instance)); err != nil {
				return nil, err
			}
			if err := noneRefused(p.knownLeak(cfg)); err != nil {
				return nil, err
			}
		}
		if spec.Egress == protocol.EgressTrusted {
			p.Logger.Printf("egress trusted: making pod %s for machine %q, named in trusted_machines: it may reach the LAN and the tailnet", name, cleanText(spec.Name))
		}
		pod, err = pods.Create(ctx, podFor(spec, size, cfg, instance), metav1.CreateOptions{})
		if err == nil {
			return pod, nil
		}
		if !kerrors.IsAlreadyExists(err) || attempt >= 2 {
			return nil, unavailable(err)
		}
	}
}

// waitGone waits for a deleted pod to be gone, within DeleteWait.
func (p *Plugin) waitGone(ctx context.Context, pods podClient, name string) error {
	deadline := time.After(p.DeleteWait)
	for {
		_, err := pods.Get(ctx, name, metav1.GetOptions{})
		if kerrors.IsNotFound(err) {
			return nil
		}
		if err != nil {
			return unavailable(err)
		}
		select {
		case <-ctx.Done():
			return &rpc.Error{Code: rpc.CodeUnavailable, Message: "the previous pod is still stopping; try again shortly"}
		case <-deadline:
			return &rpc.Error{Code: rpc.CodeUnavailable, Message: "the previous pod is still stopping; try again shortly"}
		case <-time.After(p.Poll):
		}
	}
}

type podClient interface {
	Get(ctx context.Context, name string, opts metav1.GetOptions) (*corev1.Pod, error)
}

// machine is one machine's Secret (its record) and pod, if any.
func (p *Plugin) machine(ctx context.Context, client kubernetes.Interface, cfg Config, host protocol.HostInfo, id string) (*corev1.Secret, protocol.EnvironmentSpec, *corev1.Pod, error) {
	if !idPattern.MatchString(id) {
		return nil, protocol.EnvironmentSpec{}, nil, notFound(id)
	}
	sec, err := client.CoreV1().Secrets(cfg.Namespace).Get(ctx, secretName(id), metav1.GetOptions{})
	if kerrors.IsNotFound(err) {
		return nil, protocol.EnvironmentSpec{}, nil, notFound(id)
	}
	if err != nil {
		return nil, protocol.EnvironmentSpec{}, nil, unavailable(err)
	}
	if sec.Labels[protocol.LabelInstance] != host.InstanceID {
		// Another server's machine: invisible to this one.
		return nil, protocol.EnvironmentSpec{}, nil, notFound(id)
	}
	spec, err := specFrom(sec)
	if err != nil {
		return nil, spec, nil, err
	}
	pod, err := client.CoreV1().Pods(cfg.Namespace).Get(ctx, podName(id), metav1.GetOptions{})
	if kerrors.IsNotFound(err) {
		pod = nil
	} else if err != nil {
		return nil, spec, nil, unavailable(err)
	}
	return sec, spec, pod, nil
}

// environment is a machine as the host sees it: an egress "none" one
// running only once its node is known to confine it (nodeGate), and one
// whose image is being pulled saying so, as progress the host waits out
// (LOOM-203).
func (p *Plugin) environment(ctx context.Context, pod *corev1.Pod, spec protocol.EnvironmentSpec, cfg Config, client kubernetes.Interface, instance string, sec *corev1.Secret) protocol.Environment {
	env := protocol.Environment{
		ID: spec.ID, Address: cfg.address(spec.ID), Size: spec.Size, Persistent: spec.Persistent, Egress: spec.Egress,
		CreatedAt: createdFrom(sec, p.Now()),
	}
	if pod == nil {
		p.unwatch(cfg, podName(spec.ID))
		env.Status, env.Reason = protocol.EnvStopped, ""
		return env
	}
	env.Status, env.Reason = statusOf(pod)
	if env.Status == protocol.EnvCreating {
		if reason, ok := p.pulling(ctx, client, cfg, pod); ok {
			env.Reason, env.Progress = reason, protocol.ProgressImagePull
		}
	}
	if spec.Egress == protocol.EgressNone {
		env.Status, env.Reason = p.nodeGate(cfg, client, instance, pod, env.Status, env.Reason)
	}
	env.Status, env.Reason = trustGate(cfg, spec, env.Status, env.Reason)
	env.ImageDigest = digestOf(pod)
	return env
}

func (p *Plugin) GetTarget(ctx context.Context, id string) (protocol.Environment, error) {
	cfg, client, host, err := p.state()
	if err != nil {
		return protocol.Environment{}, err
	}
	sec, spec, pod, err := p.machine(ctx, client, cfg, host, id)
	if err != nil {
		return protocol.Environment{}, err
	}
	return p.environment(ctx, pod, spec, cfg, client, host.InstanceID, sec), nil
}

// listSecrets is this server's machines' records.
func (p *Plugin) listSecrets(ctx context.Context, client kubernetes.Interface, cfg Config, instance string) ([]corev1.Secret, error) {
	list, err := client.CoreV1().Secrets(cfg.Namespace).List(ctx, metav1.ListOptions{LabelSelector: instanceSelector(instance)})
	if err != nil {
		return nil, unavailable(err)
	}
	return list.Items, nil
}

func (p *Plugin) ListTargets(ctx context.Context) ([]protocol.Environment, error) {
	cfg, client, host, err := p.state()
	if err != nil {
		return nil, err
	}
	secrets, err := p.listSecrets(ctx, client, cfg, host.InstanceID)
	if err != nil {
		return nil, err
	}
	podList, err := client.CoreV1().Pods(cfg.Namespace).List(ctx, metav1.ListOptions{LabelSelector: instanceSelector(host.InstanceID)})
	if err != nil {
		return nil, unavailable(err)
	}
	pods := map[string]*corev1.Pod{}
	for i := range podList.Items {
		pods[podList.Items[i].Name] = &podList.Items[i]
	}
	out := []protocol.Environment{}
	for i := range secrets {
		spec, err := specFrom(&secrets[i])
		if err != nil {
			p.Logger.Printf("skipping %s: %v", secrets[i].Name, err)
			continue
		}
		out = append(out, p.environment(ctx, pods[podName(spec.ID)], spec, cfg, client, host.InstanceID, &secrets[i]))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (p *Plugin) StartTarget(ctx context.Context, id string) error {
	cfg, client, host, err := p.state()
	if err != nil {
		return err
	}
	sec, spec, pod, err := p.machine(ctx, client, cfg, host, id)
	if err != nil {
		return err
	}
	// A trusted one no longer named in trusted_machines is refused,
	// whether or not its pod is there (LOOM-226).
	if err := trustRefused(cfg, spec); err != nil {
		return err
	}
	if pod != nil && pod.DeletionTimestamp == nil {
		// Already there; a "none" one on a node known not to confine it
		// is refused, not reported started (LOOM-208).
		if spec.Egress == protocol.EgressNone {
			return noneRefused(p.nodeOpen(cfg, pod.Spec.NodeName))
		}
		return nil
	}
	size, ok := cfg.size(spec.Size)
	if !ok {
		return invalidParams("the machine's size %q is no longer offered; recreate it with one of %s", spec.Size, cfg.sizeNames())
	}
	if err := p.requireNone(ctx, cfg, client, host.InstanceID, spec); err != nil {
		return err
	}
	_, err = p.ensurePod(ctx, client, cfg, spec, size, sec.Labels[protocol.LabelInstance])
	return err
}

func (p *Plugin) StopTarget(ctx context.Context, id string) error {
	cfg, client, host, err := p.state()
	if err != nil {
		return err
	}
	if _, _, _, err := p.machine(ctx, client, cfg, host, id); err != nil {
		return err
	}
	if err := p.deletePod(ctx, client, cfg, id, 30); err != nil {
		return err
	}
	p.unwatch(cfg, podName(id))
	return nil
}

func (p *Plugin) deletePod(ctx context.Context, client kubernetes.Interface, cfg Config, id string, grace int64) error {
	err := client.CoreV1().Pods(cfg.Namespace).Delete(ctx, podName(id), metav1.DeleteOptions{GracePeriodSeconds: ptr(grace)})
	if err != nil && !kerrors.IsNotFound(err) {
		return unavailable(err)
	}
	return nil
}

func (p *Plugin) RecreateTarget(ctx context.Context, id string, spec protocol.EnvironmentSpec) (protocol.Environment, error) {
	cfg, client, host, err := p.state()
	if err != nil {
		return protocol.Environment{}, err
	}
	if spec.ID == "" {
		spec.ID = id
	}
	if spec.ID != id {
		return protocol.Environment{}, invalidParams("the spec's id differs from the machine's")
	}
	if err := validateSpec(spec, cfg, host); err != nil {
		return protocol.Environment{}, err
	}
	sec, old, _, err := p.machine(ctx, client, cfg, host, id)
	if err != nil {
		return protocol.Environment{}, err
	}
	if spec.Persistent != old.Persistent {
		return protocol.Environment{}, invalidParams("a machine can't change between persistent and ephemeral")
	}
	if err := p.requireNone(ctx, cfg, client, host.InstanceID, spec); err != nil {
		return protocol.Environment{}, err
	}
	size, _ := cfg.size(spec.Size)
	instance := sec.Labels[protocol.LabelInstance]
	// The record follows the new spec (secrets update, which the Role
	// grants); the creation time stays.
	fresh := secretFor(spec, instance, createdFrom(sec, p.Now()))
	sec.Labels, sec.Data = fresh.Labels, fresh.Data
	for k, v := range fresh.Annotations {
		sec.Annotations[k] = v
	}
	if sec, err = client.CoreV1().Secrets(cfg.Namespace).Update(ctx, sec, metav1.UpdateOptions{}); err != nil {
		return protocol.Environment{}, unavailable(err)
	}
	if err := p.deletePod(ctx, client, cfg, id, 5); err != nil {
		return protocol.Environment{}, err
	}
	// The old pod's node is no longer this machine's; the new pod's is
	// watched once it has one, if it is still "none".
	p.unwatch(cfg, podName(id))
	pod, err := p.ensurePod(ctx, client, cfg, spec, size, instance)
	if err != nil {
		return protocol.Environment{}, err
	}
	return p.environment(ctx, pod, spec, cfg, client, instance, sec), nil
}

func (p *Plugin) DestroyTarget(ctx context.Context, id string) error {
	cfg, client, host, err := p.state()
	if err != nil {
		return err
	}
	if !idPattern.MatchString(id) {
		return nil
	}
	sec, err := client.CoreV1().Secrets(cfg.Namespace).Get(ctx, secretName(id), metav1.GetOptions{})
	if kerrors.IsNotFound(err) {
		return nil // idempotent
	}
	if err != nil {
		return unavailable(err)
	}
	if sec.Labels[protocol.LabelInstance] != host.InstanceID {
		return nil // another server's: not ours to destroy
	}
	if err := p.deletePod(ctx, client, cfg, id, 5); err != nil {
		return err
	}
	if err := client.CoreV1().PersistentVolumeClaims(cfg.Namespace).Delete(ctx, pvcName(id), metav1.DeleteOptions{}); err != nil && !kerrors.IsNotFound(err) {
		return unavailable(err)
	}
	if err := client.CoreV1().Secrets(cfg.Namespace).Delete(ctx, secretName(id), metav1.DeleteOptions{}); err != nil && !kerrors.IsNotFound(err) {
		return unavailable(err)
	}
	p.unwatch(cfg, podName(id))
	return nil
}

func (p *Plugin) TargetHealth(ctx context.Context, id string) (protocol.EnvironmentHealth, error) {
	cfg, client, host, err := p.state()
	if err != nil {
		return protocol.EnvironmentHealth{}, err
	}
	_, spec, pod, err := p.machine(ctx, client, cfg, host, id)
	if err != nil {
		return protocol.EnvironmentHealth{}, err
	}
	if pod == nil {
		p.unwatch(cfg, podName(id))
		return protocol.EnvironmentHealth{Status: protocol.EnvStopped}, nil
	}
	h := protocol.EnvironmentHealth{Restarts: restartsOf(pod), ImageDigest: digestOf(pod)}
	h.Status, h.Reason = statusOf(pod)
	if reason, ok := p.pulling(ctx, client, cfg, pod); ok && h.Status == protocol.EnvCreating {
		h.Reason = reason
	} else if h.Status == protocol.EnvError || h.Status == protocol.EnvCreating {
		if ev := p.lastEvent(ctx, client, cfg, podName(id)); ev != "" {
			h.Reason = truncate(h.Reason+" ("+ev+")", 500)
		}
	}
	if spec.Egress == protocol.EgressNone {
		h.Status, h.Reason = p.nodeGate(cfg, client, host.InstanceID, pod, h.Status, h.Reason)
	}
	h.Status, h.Reason = trustGate(cfg, spec, h.Status, h.Reason)
	return h, nil
}

// lastEvent is the newest Event about the pod, in the cluster's words.
func (p *Plugin) lastEvent(ctx context.Context, client kubernetes.Interface, cfg Config, pod string) string {
	items := podEvents(ctx, client, cfg.Namespace, pod)
	if len(items) == 0 {
		return ""
	}
	return oneLine(items[0].Reason + ": " + items[0].Message)
}

// podEvents is the Events about the pod, newest first.
func podEvents(ctx context.Context, client kubernetes.Interface, namespace, pod string) []corev1.Event {
	list, err := client.CoreV1().Events(namespace).List(ctx, metav1.ListOptions{FieldSelector: "involvedObject.kind=Pod,involvedObject.name=" + pod})
	if err != nil {
		return nil
	}
	var items []corev1.Event
	for _, e := range list.Items {
		if e.InvolvedObject.Name == pod {
			items = append(items, e)
		}
	}
	sort.SliceStable(items, func(i, j int) bool { return eventTime(items[i]).After(eventTime(items[j])) })
	return items
}

// The kubelet's Events about pulling a pod's image.
var pullEvents = map[string]bool{"Pulling": true, "Pulled": true, "Failed": true, "BackOff": true, "ErrImageNeverPull": true, "InspectFailed": true}

// pulling is whether the pod's image is being pulled, and the reason to
// show for it (LOOM-203): the pod is scheduled, its container hasn't
// started, and the kubelet's latest word on the image is "Pulling",
// with no "Pulled", failure or back-off since. A pull that failed is
// the container's waiting reason, an error (statusOf); one stalled
// without progress is failed by the runtime (containerd's pull progress
// timeout), so "Pulling" as the latest word is a pull still moving.
func (p *Plugin) pulling(ctx context.Context, client kubernetes.Interface, cfg Config, pod *corev1.Pod) (string, bool) {
	if pod.Status.Phase != corev1.PodPending || pod.Spec.NodeName == "" {
		return "", false
	}
	for _, cs := range pod.Status.ContainerStatuses {
		if cs.State.Waiting == nil || cs.State.Waiting.Reason != "ContainerCreating" {
			return "", false
		}
	}
	return pullReason(podEvents(ctx, client, cfg.Namespace, pod.Name), pod.Spec.NodeName, p.Now())
}

// pullReason is pulling's verdict from the pod's events, newest first.
func pullReason(events []corev1.Event, node string, now time.Time) (string, bool) {
	for _, e := range events {
		if !pullEvents[e.Reason] {
			continue
		}
		if e.Reason != "Pulling" {
			return "", false
		}
		since := e.FirstTimestamp.Time
		if since.IsZero() {
			since = eventTime(e)
		}
		reason := "pulling the image on node " + node
		if d := now.Sub(since); d > 0 {
			reason += " (for " + d.Round(time.Second).String() + ")"
		}
		return reason + ": " + oneLine(e.Message), true
	}
	return "", false
}

func eventTime(e corev1.Event) time.Time {
	if !e.LastTimestamp.IsZero() {
		return e.LastTimestamp.Time
	}
	if !e.EventTime.IsZero() {
		return e.EventTime.Time
	}
	return e.CreationTimestamp.Time
}

var sessionPattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

// TargetAttachCommands attaches onto socket, the one the host runs the
// machine's sessions on over ssh (its instance's, LOOM-210; the image
// starts no tmux itself).
func (p *Plugin) TargetAttachCommands(ctx context.Context, id, session, socket string) ([]protocol.AttachCommand, error) {
	return p.attachCommands(ctx, id, session, socket, false)
}

// TargetAttachCommandsReadOnly is the same attach with tmux's -r
// (LOOM-272, sdk.ReadOnlyAttacher): for a person who only watches,
// nothing typed reaches the pane.
func (p *Plugin) TargetAttachCommandsReadOnly(ctx context.Context, id, session, socket string) ([]protocol.AttachCommand, error) {
	return p.attachCommands(ctx, id, session, socket, true)
}

func (p *Plugin) attachCommands(ctx context.Context, id, session, socket string, readOnly bool) ([]protocol.AttachCommand, error) {
	cfg, client, host, err := p.state()
	if err != nil {
		return nil, err
	}
	if !sessionPattern.MatchString(session) {
		return nil, invalidParams("session must be letters, digits, dots, dashes and underscores")
	}
	if !protocol.ValidTmuxSocket(socket) {
		return nil, invalidParams("socket must be letters, digits, '-' and '_'")
	}
	if _, _, _, err := p.machine(ctx, client, cfg, host, id); err != nil {
		return nil, err
	}
	// Every argument is from a validated grammar with no spaces or shell
	// characters, so the line to paste is the arguments joined.
	argv := []string{"kubectl", "-n", cfg.Namespace, "exec", "-it", podName(id), "--", "tmux", "-L", socket, "attach"}
	if readOnly {
		argv = append(argv, "-r")
	}
	argv = append(argv, "-t", session)
	return []protocol.AttachCommand{{Via: "kubectl", Command: strings.Join(argv, " "), Argv: argv}}, nil
}

func itoa(n int) string { return strconv.Itoa(n) }
