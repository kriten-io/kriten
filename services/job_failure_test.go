package services

import (
	"strings"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
)

func terminated(exitCode int32, reason string) corev1.ContainerState {
	return corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: exitCode, Reason: reason}}
}

func waitingFor(reason string) corev1.ContainerState {
	return corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: reason}}
}

func TestPodFailureApplicationContainerExit(t *testing.T) {
	pod := &corev1.Pod{Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{
		{Name: "app", Ready: false, State: terminated(1, "Error")},
	}}}

	reason, imagePull := podFailure(pod)
	if imagePull {
		t.Fatal("a non-zero exit is not an image pull failure")
	}
	if want := "application container failed with exit code 1 (reason: Error)"; reason != want {
		t.Fatalf("reason = %q, want %q", reason, want)
	}
}

func TestPodFailureInitContainerClone(t *testing.T) {
	pod := &corev1.Pod{Status: corev1.PodStatus{InitContainerStatuses: []corev1.ContainerStatus{
		{Name: "init", Ready: false, State: terminated(128, "Error")},
	}}}

	reason, imagePull := podFailure(pod)
	if imagePull {
		t.Fatal("a non-zero exit is not an image pull failure")
	}
	if want := "failed to clone repo: wrong repo url or incorrect credentials."; reason != want {
		t.Fatalf("reason = %q, want %q", reason, want)
	}
}

// An init container killed for OOM used to return an error and leave the job
// stuck as running. It must now produce a failure reason.
func TestPodFailureInitContainerOOMKilled(t *testing.T) {
	pod := &corev1.Pod{Status: corev1.PodStatus{InitContainerStatuses: []corev1.ContainerStatus{
		{Name: "init", Ready: false, State: terminated(137, "OOMKilled")},
	}}}

	reason, imagePull := podFailure(pod)
	if imagePull {
		t.Fatal("OOM is not an image pull failure")
	}
	if want := "init container failed with exit code 137 (reason: OOMKilled)"; reason != want {
		t.Fatalf("reason = %q, want %q", reason, want)
	}
}

func TestPodFailureImagePullReturnsFlag(t *testing.T) {
	pod := &corev1.Pod{Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{
		{Name: "app", Ready: false, State: waitingFor("ImagePullBackOff")},
	}}}

	reason, imagePull := podFailure(pod)
	if !imagePull {
		t.Fatal("expected image pull failure")
	}
	if !strings.Contains(reason, "application container image") {
		t.Fatalf("unexpected reason %q", reason)
	}
}

func TestPodFailureHealthyPod(t *testing.T) {
	pod := &corev1.Pod{Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{
		{Name: "app", Ready: true, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}},
	}}}

	if reason, imagePull := podFailure(pod); reason != "" || imagePull {
		t.Fatalf("healthy pod reported failure: %q, %v", reason, imagePull)
	}
}

func TestJobStatusFromK8s(t *testing.T) {
	failedCondition := batchv1.JobCondition{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}

	cases := map[string]struct {
		job  batchv1.Job
		want string
	}{
		"fresh job": {
			job:  batchv1.Job{},
			want: "running",
		},
		"one pod failed, retry in progress": {
			job:  batchv1.Job{Status: batchv1.JobStatus{Failed: 1}},
			want: "running",
		},
		"retries exhausted": {
			job:  batchv1.Job{Status: batchv1.JobStatus{Failed: 2, Conditions: []batchv1.JobCondition{failedCondition}}},
			want: "failed",
		},
		"succeeded": {
			job:  batchv1.Job{Status: batchv1.JobStatus{Succeeded: 1}},
			want: "completed",
		},
	}

	for name, tc := range cases {
		if got := jobStatusFromK8s(&tc.job); got != tc.want {
			t.Errorf("%s: status = %q, want %q", name, got, tc.want)
		}
	}
}

func TestTruncateStdoutTailKeepsEnd(t *testing.T) {
	short := "hello\n"
	if got := truncateStdoutTail(short); got != short {
		t.Fatalf("short output changed: %q", got)
	}

	long := strings.Repeat("a", jobStdoutMaxBytes) + "Traceback: final error"
	got := truncateStdoutTail(long)
	if !strings.HasPrefix(got, "[output truncated: showing last ") {
		t.Fatalf("missing truncation marker: %.60q", got)
	}
	if !strings.HasSuffix(got, "Traceback: final error") {
		t.Fatal("tail of the output was lost")
	}
}

func TestTruncateStdoutTailKeepsUTF8Valid(t *testing.T) {
	// Each rune is 3 bytes, so the cut point lands inside a rune.
	long := strings.Repeat("€", jobStdoutMaxBytes)
	got := truncateStdoutTail(long)
	body := got[strings.Index(got, "\n")+1:]
	if strings.ContainsRune(body, '\uFFFD') || !strings.HasPrefix(body, "€") {
		t.Fatalf("truncation split a multi-byte rune")
	}
}
