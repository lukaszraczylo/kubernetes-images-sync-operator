package raczylocom

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"

	raczylocomv1 "github.com/lukaszraczylo/kubernetes-images-sync-operator/api/raczylo.com/v1"
	"github.com/lukaszraczylo/kubernetes-images-sync-operator/internal/shared"
)

const hostile = `'; touch pwned; echo $(touch pwned) "` + "`touch pwned`" + `" $(AWS_REGION) $$ #`

// runJob runs a Job's script in a real shell with stubs that record their argv.
func (s *ControllerTestSuite) runJob(job *batchv1.Job) [][]string {
	t := s.T()
	dir := t.TempDir()
	log := filepath.Join(dir, "argv")
	stub := "#!/bin/sh\n{ printf '%s\\0' \"$(basename \"$0\")\" \"$@\"; printf '\\1'; } >> '" + log + "'\n"
	for _, name := range []string{"podman", "worker", "rm"} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(stub), 0o700))
	}
	container := job.Spec.Template.Spec.Containers[0]
	// Same expansion the kubelet applies to args.
	script := container.Args[2]
	pairs := make([]string, 0, 2+2*len(container.Env))
	pairs = append(pairs, "$$", "$")
	for _, env := range container.Env {
		pairs = append(pairs, "$("+env.Name+")", env.Value)
	}
	script = strings.NewReplacer(pairs...).Replace(script)

	cmd := exec.Command("/bin/bash", "-c", script)
	cmd.Dir = dir
	cmd.Env = []string{"PATH=" + dir + ":/usr/bin:/bin"}
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s\n%s", out, script)
	_, err = os.Stat(filepath.Join(dir, "pwned"))
	require.True(t, os.IsNotExist(err), "injected command ran: %s", script)

	raw, err := os.ReadFile(log)
	require.NoError(t, err)
	records := strings.Split(strings.TrimSuffix(string(raw), "\x01"), "\x01")
	calls := make([][]string, 0, len(records))
	for _, call := range records {
		calls = append(calls, strings.Split(strings.TrimSuffix(call, "\x00"), "\x00"))
	}
	return calls
}

func (s *ControllerTestSuite) hostileExport(value, target string) *raczylocomv1.ClusterImageExport {
	return s.createClusterImageExport("hostile", func(e *raczylocomv1.ClusterImageExport) {
		e.Spec.BasePath = value
		e.Spec.Storage.StorageTarget = target
		e.Spec.Storage.S3 = raczylocomv1.ClusterImageStorageS3{
			Bucket: value, Region: value, Endpoint: value, AccessKey: value, SecretKey: value,
		}
	})
}

func (s *ControllerTestSuite) TestBackupJob_HostileValuesStayInert() {
	for _, value := range []string{hostile, "-rf"} {
		for _, target := range []string{shared.STORAGE_S3, shared.STORAGE_FILE} {
			export := s.hostileExport(value, target)
			image := s.createClusterImage("img", "hostile", func(ci *raczylocomv1.ClusterImage) {
				ci.Spec.FullName, ci.Spec.ExportPath, ci.Spec.ExportName, ci.Spec.Storage = value, value, value, target
			})
			c := s.newFakeClient(image)
			r := &ClusterImageReconciler{Client: c, Scheme: s.scheme}
			require.NoError(s.T(), r.createBackupJob(s.ctx, image, export))
			jobs := s.jobs(c)
			require.Len(s.T(), jobs, 1)

			calls := s.runJob(&jobs[0])
			require.Len(s.T(), calls, 4)
			assert.Equal(s.T(), []string{"podman", "pull", "--", value}, calls[0])
			assert.Equal(s.T(), []string{"--", value}, calls[1][len(calls[1])-2:])
			worker := calls[2]
			require.Equal(s.T(), "--", worker[len(worker)-3])
			assert.True(s.T(), strings.HasSuffix(worker[len(worker)-1], ".tar"))
			assert.Contains(s.T(), worker[len(worker)-1], value+"/"+value+"/")
			if target == shared.STORAGE_S3 {
				secrets := s.listSecrets(c)
				require.Len(s.T(), secrets, 1)
				assert.Equal(s.T(), value, secrets[0].StringData[secretKeyEnv])
				assert.NotContains(s.T(), worker, "--aws_secret_access_key="+value)
				assert.Contains(s.T(), worker, "--endpoint_url="+value)
			}
		}
	}
}

func (s *ControllerTestSuite) TestCleanupJob_HostileValuesStayInert() {
	for _, value := range []string{hostile, "-rf"} {
		for _, target := range []string{shared.STORAGE_S3, shared.STORAGE_FILE} {
			c := s.newFakeClient()
			r := &ClusterImageExportReconciler{Client: c, Scheme: s.scheme}
			require.NoError(s.T(), r.runCleanupJob(s.ctx, s.hostileExport(value, target)))
			jobs := s.jobs(c)
			require.Len(s.T(), jobs, 1)

			calls := s.runJob(&jobs[0])
			require.Len(s.T(), calls, 1)
			call := calls[0]
			assert.Equal(s.T(), "--", call[len(call)-2])
			assert.Contains(s.T(), call[len(call)-1], value+"/hostile/")
		}
	}
}

func (s *ControllerTestSuite) TestBackupJob_RoleARNStaysInert() {
	params := shared.SetupS3Params(raczylocomv1.ClusterImageStorageS3{UseRole: true, RoleARN: hostile})
	cmd := exec.Command("/bin/bash", "-c", "printf '%s\\n' "+strings.Join(params, " "))
	cmd.Dir = s.T().TempDir()
	out, err := cmd.Output()
	require.NoError(s.T(), err)
	assert.Equal(s.T(), "--use_role\n--role_name="+hostile+"\n", string(out))
}
