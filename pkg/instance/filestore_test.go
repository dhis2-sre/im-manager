package instance

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/dhis2-sre/im-manager/pkg/kube"
	"github.com/dhis2-sre/im-manager/pkg/model"
	"github.com/minio/minio-go/v7"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

// fakeBackupSource serves a fixed set of objects from memory.
type fakeBackupSource struct {
	objects map[string][]byte
}

func (f fakeBackupSource) List(ctx context.Context) (<-chan BackupObject, error) {
	ch := make(chan BackupObject)
	go func() {
		defer close(ch)
		for path, data := range f.objects {
			select {
			case ch <- BackupObject{Path: path, Size: int64(len(data))}:
			case <-ctx.Done():
				return
			}
		}
	}()
	return ch, nil
}

func (f fakeBackupSource) Get(ctx context.Context, path string) (io.ReadCloser, error) {
	data, ok := f.objects[path]
	if !ok {
		return nil, fmt.Errorf("object not found: %s", path)
	}
	return io.NopCloser(bytes.NewReader(data)), nil
}

func TestWriteTarGzConcurrent(t *testing.T) {
	objects := make(map[string][]byte)
	for i := 0; i < 500; i++ { // more objects than filestoreReadWorkers, to exercise the pool
		objects[fmt.Sprintf("apps/app-%03d/file.txt", i)] = []byte(fmt.Sprintf("content-%d", i))
	}

	var buf bytes.Buffer
	require.NoError(t, writeTarGz(context.Background(), fakeBackupSource{objects: objects}, &buf))

	entries := extractTarGz(t, buf.Bytes())
	require.Len(t, entries, len(objects)) // no objects dropped despite concurrency
	for path, data := range objects {
		assert.Equal(t, data, entries[path], "content mismatch for %s", path)
	}
}

// failingBackupSource lists objects but fails Get for one path.
type failingBackupSource struct {
	objects  map[string][]byte
	failPath string
}

func (f failingBackupSource) List(ctx context.Context) (<-chan BackupObject, error) {
	ch := make(chan BackupObject)
	go func() {
		defer close(ch)
		for path, data := range f.objects {
			select {
			case ch <- BackupObject{Path: path, Size: int64(len(data))}:
			case <-ctx.Done():
				return
			}
		}
	}()
	return ch, nil
}

func (f failingBackupSource) Get(ctx context.Context, path string) (io.ReadCloser, error) {
	if path == f.failPath {
		return nil, fmt.Errorf("boom fetching %s", path)
	}
	return io.NopCloser(bytes.NewReader(f.objects[path])), nil
}

func TestWriteTarGzPropagatesGetError(t *testing.T) {
	objects := make(map[string][]byte)
	for i := 0; i < 200; i++ { // more objects than filestoreReadWorkers, so a failure races other fetches
		objects[fmt.Sprintf("apps/app-%03d/file.txt", i)] = []byte("x")
	}
	src := failingBackupSource{objects: objects, failPath: "apps/app-100/file.txt"}

	// in a goroutine so a deadlock regression fails the test instead of hanging it
	done := make(chan error, 1)
	go func() { done <- writeTarGz(context.Background(), src, io.Discard) }()

	select {
	case err := <-done:
		require.Error(t, err)
		assert.Contains(t, err.Error(), "boom")
	case <-time.After(15 * time.Second):
		t.Fatal("writeTarGz did not return - the concurrent fetch likely deadlocked on a Get error")
	}
}

func TestWriteTarGzStreamsLargeObjects(t *testing.T) {
	// lower the buffering threshold so small test objects exercise both the buffered and the direct-stream paths
	orig := filestoreMaxBufferedObject
	filestoreMaxBufferedObject = 4
	defer func() { filestoreMaxBufferedObject = orig }()

	objects := map[string][]byte{
		"small/a.txt": []byte("hi"),                    // <= threshold: buffered
		"large/b.bin": bytes.Repeat([]byte("x"), 1024), // > threshold: streamed directly
	}

	var buf bytes.Buffer
	require.NoError(t, writeTarGz(context.Background(), fakeBackupSource{objects: objects}, &buf))

	entries := extractTarGz(t, buf.Bytes())
	require.Len(t, entries, len(objects))
	for path, data := range objects {
		assert.Equal(t, data, entries[path], "content mismatch for %s", path)
	}
}

func TestFilestoreStreamerForS3(t *testing.T) {
	s := Service{logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	core := &model.DeploymentInstance{Parameters: model.DeploymentInstanceParameters{
		"STORAGE_TYPE": {Value: "s3"},
		"S3_BUCKET":    {Value: "my-bucket"},
		"S3_REGION":    {Value: "eu-west-1"},
		"S3_IDENTITY":  {Value: "identity"},
		"S3_SECRET":    {Value: "secret"},
	}}

	// only s3 is unit-testable here; minio/filesystem resolve a pod and are covered by integration tests
	streamer, err := s.filestoreStreamerFor(context.Background(), core, model.Cluster{})
	require.NoError(t, err)
	assert.IsType(t, s3APISource{}, streamer)
}

type fakeExecutor struct {
	gotNamespace string
	gotPod       string
	gotContainer string
	gotCommand   []string
	stdout       string
	stderr       string
	err          error
}

func (f *fakeExecutor) Exec(ctx context.Context, namespace, podName, container string, command []string, stdout, stderr io.Writer) error {
	f.gotNamespace, f.gotPod, f.gotContainer, f.gotCommand = namespace, podName, container, command
	if f.stdout != "" {
		_, _ = io.WriteString(stdout, f.stdout)
	}
	if f.stderr != "" {
		_, _ = io.WriteString(stderr, f.stderr)
	}
	return f.err
}

func TestExecStreamerCopiesStdout(t *testing.T) {
	exec := &fakeExecutor{stdout: "tar-bytes"}
	s := execStreamer{podExec: podExec{executor: exec, namespace: "ns", podName: "pod", container: "minio"}, command: []string{"sh", "-c", "x"}}

	var buf strings.Builder
	require.NoError(t, s.stream(context.Background(), &buf))

	assert.Equal(t, "tar-bytes", buf.String())
	assert.Equal(t, "ns", exec.gotNamespace)
	assert.Equal(t, "pod", exec.gotPod)
	assert.Equal(t, "minio", exec.gotContainer)
}

func TestExecStreamerWrapsStderrOnError(t *testing.T) {
	exec := &fakeExecutor{stderr: "mc: boom", err: fmt.Errorf("exit 1")}
	s := execStreamer{podExec: podExec{executor: exec, namespace: "ns", podName: "pod", container: "minio"}, command: []string{"sh"}}

	err := s.stream(context.Background(), io.Discard)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "exit 1")
	assert.Contains(t, err.Error(), "mc: boom")
}

// recordingExecutor records every Exec call; per-call stdout and errors are keyed by call index.
type recordingExecutor struct {
	calls   [][]string
	ctxErrs []error
	stdouts map[int]string
	stderrs map[int]string
	errs    map[int]error
}

func (r *recordingExecutor) Exec(ctx context.Context, namespace, podName, container string, command []string, stdout, stderr io.Writer) error {
	i := len(r.calls)
	r.calls = append(r.calls, command)
	r.ctxErrs = append(r.ctxErrs, ctx.Err())
	if s := r.stdouts[i]; s != "" {
		_, _ = io.WriteString(stdout, s)
	}
	if s := r.stderrs[i]; s != "" {
		_, _ = io.WriteString(stderr, s)
	}
	return r.errs[i]
}

func TestMinioExecSourceMirrorsTarsAndCleansUp(t *testing.T) {
	exec := &recordingExecutor{stdouts: map[int]string{
		0: "/tmp/im-filestore-backup-abc123\n", // call 0 = mktemp (trailing newline must be trimmed)
		2: "tar-bytes",                         // call 2 = tar
	}}
	src := minioExecSource{podExec{executor: exec, namespace: "ns", podName: "pod", container: "minio"}}

	var buf strings.Builder
	require.NoError(t, src.stream(context.Background(), &buf))

	assert.Equal(t, "tar-bytes", buf.String())
	require.Len(t, exec.calls, 4)
	assert.Equal(t, []string{"mktemp", "-d", "/tmp/im-filestore-backup-XXXXXXXX"}, exec.calls[0])
	assert.Equal(t, []string{"env", "MC_HOST_backup=http://dhisdhis:dhisdhis@127.0.0.1:9000", "mc", "mirror", "--quiet", "backup/dhis2", "/tmp/im-filestore-backup-abc123"}, exec.calls[1])
	assert.Equal(t, kube.Lingering("tar", "-C", "/tmp/im-filestore-backup-abc123", "-czf", "-", "."), exec.calls[2])
	assert.Equal(t, []string{"rm", "-rf", "/tmp/im-filestore-backup-abc123"}, exec.calls[3])
}

func TestMinioExecSourceMirrorErrorSkipsTarButCleansUp(t *testing.T) {
	exec := &recordingExecutor{
		stdouts: map[int]string{0: "/tmp/im-filestore-backup-abc123"}, // call 0 = mktemp
		errs:    map[int]error{1: fmt.Errorf("exit 1")},               // call 1 = mirror
		stderrs: map[int]string{1: "mc: mirror failed"},
	}
	src := minioExecSource{podExec{executor: exec, namespace: "ns", podName: "pod", container: "minio"}}

	err := src.stream(context.Background(), io.Discard)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "exit 1")
	assert.Contains(t, err.Error(), "mc: mirror failed")

	require.Len(t, exec.calls, 3) // mktemp, mirror (failed), then cleanup; no tar
	assert.Equal(t, "mc", exec.calls[1][2])
	assert.Equal(t, []string{"rm", "-rf", "/tmp/im-filestore-backup-abc123"}, exec.calls[2])
}

func TestMinioExecSourceMktempErrorSkipsCleanup(t *testing.T) {
	exec := &recordingExecutor{
		errs:    map[int]error{0: fmt.Errorf("exit 1")}, // call 0 = mktemp
		stderrs: map[int]string{0: "mktemp: no space"},
	}
	src := minioExecSource{podExec{executor: exec, namespace: "ns", podName: "pod", container: "minio"}}

	err := src.stream(context.Background(), io.Discard)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "mktemp: no space")

	require.Len(t, exec.calls, 1) // mktemp failed; nothing to mirror, tar, or clean up
}

func TestMinioExecSourceEmptyMktempPathErrors(t *testing.T) {
	exec := &recordingExecutor{stdouts: map[int]string{0: "  \n"}} // mktemp produced no path
	src := minioExecSource{podExec{executor: exec, namespace: "ns", podName: "pod", container: "minio"}}

	err := src.stream(context.Background(), io.Discard)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "empty path")

	require.Len(t, exec.calls, 1) // no rm -rf with an empty path
}

func TestFilesystemTarCommand(t *testing.T) {
	cmd := filesystemTarCommand("/opt/dhis2/")
	assert.Equal(t, kube.Lingering("tar", "-C", "/opt/dhis2/files", "-czf", "-", "."), cmd)
}

func TestGetPodByLabels(t *testing.T) {
	minioPod := &v1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name:      "test-1-minio-abc",
		Namespace: "grp",
		Labels:    map[string]string{"im-type": "minio", "im-deployment-id": "7"},
	}}
	otherPod := &v1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name:      "test-1-minio-other",
		Namespace: "grp",
		Labels:    map[string]string{"im-type": "minio", "im-deployment-id": "9"},
	}}
	ks := kube.Client{Clientset: fake.NewSimpleClientset(minioPod, otherPod)}

	pod, err := ks.GetPodByLabels(context.Background(), map[string]string{"im-type": "minio", "im-deployment-id": "7"})
	require.NoError(t, err)
	assert.Equal(t, "test-1-minio-abc", pod.Name)
	assert.Equal(t, "grp", pod.Namespace)
}

func TestGetPodByLabelsNotFound(t *testing.T) {
	ks := kube.Client{Clientset: fake.NewSimpleClientset()}
	_, err := ks.GetPodByLabels(context.Background(), map[string]string{"im-type": "minio", "im-deployment-id": "7"})
	require.Error(t, err)
}

func TestStorageTypeDefaultsToMinio(t *testing.T) {
	assert.Equal(t, "minio", storageType(&model.DeploymentInstance{}))
	withType := &model.DeploymentInstance{Parameters: model.DeploymentInstanceParameters{
		"STORAGE_TYPE": {Value: "filesystem"},
	}}
	assert.Equal(t, "filesystem", storageType(withType))
}

func TestCoreContainer(t *testing.T) {
	pod := func(names ...string) v1.Pod {
		var containers []v1.Container
		for _, name := range names {
			containers = append(containers, v1.Container{Name: name})
		}
		return v1.Pod{Spec: v1.PodSpec{Containers: containers}}
	}

	assert.Equal(t, "core", coreContainer(pod("istio-proxy", "core")).Name,
		"the DHIS2 container (named 'core') is picked even when a sidecar comes first")
	assert.Equal(t, "sidecar", coreContainer(pod("sidecar", "other")).Name,
		"with no 'core' container it falls back to the first")
	assert.Equal(t, "only", coreContainer(pod("only")).Name)
}

func dhis2Pod() v1.Pod {
	user := int64(65534)
	readOnly := true
	return v1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "dhis2-abc", Namespace: "grp"},
		Spec: v1.PodSpec{Containers: []v1.Container{{
			Name:            "dhis2",
			SecurityContext: &v1.SecurityContext{RunAsUser: &user, ReadOnlyRootFilesystem: &readOnly},
			VolumeMounts: []v1.VolumeMount{
				{Name: "dhis-conf", MountPath: "/opt/dhis2/dhis.conf", SubPath: "dhis.conf"},
				{Name: "dhis-home", MountPath: "/opt/dhis2"},
			},
		}}},
	}
}

func TestFilestoreBackupHelper(t *testing.T) {
	pod := dhis2Pod()

	helper, err := filestoreBackupHelper(pod, "/opt/dhis2/")
	require.NoError(t, err)

	assert.Equal(t, defaultFilestoreBackupImage, helper.Image)
	assert.Equal(t, []v1.VolumeMount{{Name: "dhis-home", MountPath: "/opt/dhis2", ReadOnly: true}}, helper.VolumeMounts,
		"the helper mounts the volume DHIS2 keeps its home on, read-only")
	assert.Equal(t, pod.Spec.Containers[0].SecurityContext, helper.SecurityContext,
		"the helper runs as DHIS2 does, the files are unreadable to any other user")
	assert.NotSame(t, pod.Spec.Containers[0].SecurityContext, helper.SecurityContext)
	require.Len(t, helper.Command, 3)
	assert.Contains(t, helper.Command[2], "sleep 86400", "a helper nobody stops ends by itself")
}

func TestFilestoreBackupHelperImageSetting(t *testing.T) {
	t.Setenv("FILESTORE_BACKUP_IMAGE", "registry.example/tools:1")

	helper, err := filestoreBackupHelper(dhis2Pod(), "/opt/dhis2")
	require.NoError(t, err)

	assert.Equal(t, "registry.example/tools:1", helper.Image)
}

func TestFilestoreBackupHelperNeedsTheHomeVolume(t *testing.T) {
	_, err := filestoreBackupHelper(dhis2Pod(), "/somewhere/else")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "/somewhere/else")

	// the dhis.conf mount is a sub path of another volume, not the home volume
	_, err = filestoreBackupHelper(dhis2Pod(), "/opt/dhis2/dhis.conf")
	require.Error(t, err)
}

// helperRecorder records the helper containers started and every Exec call with its container.
type helperRecorder struct {
	recordingExecutor
	started    []v1.EphemeralContainer
	startErr   error
	containers []string
}

func (h *helperRecorder) StartEphemeralContainer(ctx context.Context, namespace, podName string, container v1.EphemeralContainer) error {
	h.started = append(h.started, container)
	return h.startErr
}

func (h *helperRecorder) Exec(ctx context.Context, namespace, podName, container string, command []string, stdout, stderr io.Writer) error {
	h.containers = append(h.containers, container)
	return h.recordingExecutor.Exec(ctx, namespace, podName, container, command, stdout, stderr)
}

func TestHelperExecStreamerRunsInTheHelperAndStopsIt(t *testing.T) {
	exec := &helperRecorder{recordingExecutor: recordingExecutor{stdouts: map[int]string{0: "tar-bytes"}}}
	s := helperExecStreamer{executor: exec, namespace: "ns", podName: "pod", helper: v1.EphemeralContainer{}, command: []string{"tar"}}

	var buf strings.Builder
	require.NoError(t, s.stream(context.Background(), &buf))

	assert.Equal(t, "tar-bytes", buf.String())
	require.Len(t, exec.started, 1)
	helper := exec.started[0].Name
	assert.True(t, strings.HasPrefix(helper, "filestore-backup-"), "got %q", helper)
	assert.Equal(t, [][]string{{"tar"}, {"sh", "-c", "kill 1"}}, exec.calls)
	assert.Equal(t, []string{helper, helper}, exec.containers, "the command and the stop run in the helper, not in DHIS2")
}

func TestHelperExecStreamerStopsTheHelperAfterAFailedOrCancelledBackup(t *testing.T) {
	exec := &helperRecorder{recordingExecutor: recordingExecutor{errs: map[int]error{0: fmt.Errorf("exit 2")}, stderrs: map[int]string{0: "tar: boom"}}}
	s := helperExecStreamer{executor: exec, namespace: "ns", podName: "pod", command: []string{"tar"}}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := s.stream(ctx, io.Discard)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "tar: boom")

	require.Len(t, exec.calls, 2)
	assert.Equal(t, []string{"sh", "-c", "kill 1"}, exec.calls[1])
	assert.NoError(t, exec.ctxErrs[1], "the stop must not inherit the cancelled context")
}

func TestHelperExecStreamerDoesNotExecWithoutAHelper(t *testing.T) {
	exec := &helperRecorder{startErr: fmt.Errorf("ImagePullBackOff")}
	s := helperExecStreamer{executor: exec, namespace: "ns", podName: "pod", command: []string{"tar"}}

	err := s.stream(context.Background(), io.Discard)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "ImagePullBackOff")
	assert.Empty(t, exec.calls)
}

func TestWriteTarGzEmptySource(t *testing.T) {
	var buf bytes.Buffer
	require.NoError(t, writeTarGz(context.Background(), fakeBackupSource{objects: map[string][]byte{}}, &buf))

	assert.Empty(t, extractTarGz(t, buf.Bytes()))
	assert.NotZero(t, buf.Len(), "an empty filestore still produces a valid gzip stream, so the multipart upload gets a part")
}

func TestMinioExecSourceCleanupDetachedFromCanceledContext(t *testing.T) {
	exec := &recordingExecutor{stdouts: map[int]string{
		0: "/tmp/im-filestore-backup-abc123",
		2: "tar-bytes",
	}}
	src := minioExecSource{podExec{executor: exec, namespace: "ns", podName: "pod", container: "minio"}}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_ = src.stream(ctx, io.Discard)

	require.Len(t, exec.calls, 4)
	require.Len(t, exec.ctxErrs, 4)
	assert.Equal(t, []string{"rm", "-rf", "/tmp/im-filestore-backup-abc123"}, exec.calls[3])
	assert.Error(t, exec.ctxErrs[0], "sanity: the streaming calls run on the canceled request context")
	assert.NoError(t, exec.ctxErrs[3], "cleanup must run on a context detached from the canceled request context")
}

// fakeMinioClient serves a fixed list of ObjectInfos, including ones carrying an Err.
type fakeMinioClient struct {
	objects []minio.ObjectInfo
}

func (f fakeMinioClient) ListObjects(ctx context.Context, bucket string, opts minio.ListObjectsOptions) <-chan minio.ObjectInfo {
	ch := make(chan minio.ObjectInfo)
	go func() {
		defer close(ch)
		for _, o := range f.objects {
			select {
			case ch <- o:
			case <-ctx.Done():
				return
			}
		}
	}()
	return ch
}

func (f fakeMinioClient) GetObject(ctx context.Context, bucket, object string, opts minio.GetObjectOptions) (*minio.Object, error) {
	return nil, fmt.Errorf("not used")
}

func TestMinioBackupSourceListPropagatesError(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	client := fakeMinioClient{objects: []minio.ObjectInfo{
		{Key: "apps/a.txt", Size: 3},
		{Err: fmt.Errorf("boom listing")},
	}}
	src := NewMinioBackupSource(logger, client, "dhis2")

	ch, err := src.List(context.Background())
	require.NoError(t, err)

	var listErr error
	for object := range ch {
		if object.Err != nil {
			listErr = object.Err
		}
	}
	require.Error(t, listErr, "a listing error must be delivered as BackupObject.Err, not swallowed")
	assert.Contains(t, listErr.Error(), "boom listing")
}

func TestMinioBackupSourceListSkipsRestoreMarker(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	client := fakeMinioClient{objects: []minio.ObjectInfo{
		{Key: "apps/a.txt", Size: 3},
		{Key: filestoreRestoreMarker, Size: 10},
		{Key: "userAvatar/uid1", Size: 5},
	}}
	src := NewMinioBackupSource(logger, client, "dhis2")

	ch, err := src.List(context.Background())
	require.NoError(t, err)

	var keys []string
	for object := range ch {
		require.NoError(t, object.Err)
		keys = append(keys, object.Path)
	}
	assert.NotContains(t, keys, filestoreRestoreMarker, "the restore marker must not be swept into a backup")
	assert.ElementsMatch(t, []string{"apps/a.txt", "userAvatar/uid1"}, keys)
}
