package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestDeleteFromS3(t *testing.T) {
	const list = `<ListBucketResult><IsTruncated>false</IsTruncated><Contents><Key>dir/a.tar</Key></Contents></ListBucketResult>`
	cases := map[string]struct {
		result  string
		wantErr bool
	}{
		"all deleted": {`<DeleteResult/>`, false},
		"refused key": {`<DeleteResult><Error><Key>dir/a.tar</Key><Code>AccessDenied</Code><Message>Access Denied</Message></Error></DeleteResult>`, true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/xml")
				body := list
				if r.Method == http.MethodPost {
					body = tc.result
				}
				_, _ = w.Write([]byte(body))
			}))
			t.Cleanup(server.Close)
			endpointURL, region, awsAccessKeyID, awsSecretKey = server.URL, "us-east-1", "key", "secret"

			err := deleteFromS3("s3://bucket/dir/")

			if (err != nil) != tc.wantErr {
				t.Fatalf("error = %v, want error %v", err, tc.wantErr)
			}
		})
	}
}

func TestAssumeRoleARN(t *testing.T) {
	const arn = "arn:aws:iam::210987654321:role/backup"
	cases := map[string]struct{ role, want string }{
		"full ARN":  {arn, arn},
		"role name": {"backup", "arn:aws:iam::123456789012:role/backup"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			var assumed string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/xml")
				if r.FormValue("Action") == "GetCallerIdentity" {
					_, _ = w.Write([]byte(`<GetCallerIdentityResponse><GetCallerIdentityResult><Account>123456789012</Account></GetCallerIdentityResult></GetCallerIdentityResponse>`))
					return
				}
				assumed = r.FormValue("RoleArn")
				_, _ = w.Write([]byte(`<AssumeRoleResponse><AssumeRoleResult><Credentials><AccessKeyId>a</AccessKeyId><SecretAccessKey>b</SecretAccessKey><SessionToken>c</SessionToken><Expiration>2099-01-01T00:00:00Z</Expiration></Credentials></AssumeRoleResult></AssumeRoleResponse>`))
			}))
			t.Cleanup(server.Close)
			t.Setenv("AWS_ENDPOINT_URL_STS", server.URL)
			t.Setenv("AWS_ACCESS_KEY_ID", "key")
			t.Setenv("AWS_SECRET_ACCESS_KEY", "secret")
			region, awsAccessKeyID, awsSecretKey, useRole, roleName = "us-east-1", "", "", true, tc.role
			t.Cleanup(func() { useRole, roleName = false, "" })

			client, err := getS3Client(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if _, err := client.Options().Credentials.Retrieve(context.Background()); err != nil {
				t.Fatal(err)
			}

			if assumed != tc.want {
				t.Fatalf("assumed role %q, want %q", assumed, tc.want)
			}
		})
	}
}

func TestCopyLocal(t *testing.T) {
	dir := t.TempDir()
	source, destination := filepath.Join(dir, "source.tar"), filepath.Join(dir, "backup", "image.tar")
	if err := os.WriteFile(source, []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}
	assertBackup := func(want string) {
		t.Helper()
		got, err := os.ReadFile(destination)
		if err != nil || string(got) != want {
			t.Fatalf("backup = %q, %v, want %q", got, err, want)
		}
		entries, err := os.ReadDir(filepath.Dir(destination))
		if err != nil || len(entries) != 1 {
			t.Fatalf("entries = %v, %v, want only the backup", entries, err)
		}
	}

	if err := copyLocal(source, destination); err != nil {
		t.Fatal(err)
	}
	assertBackup("new")

	// A directory opens but cannot be read, so the copy fails midway.
	if err := copyLocal(dir, destination); err == nil {
		t.Fatal("copy of a directory succeeded")
	}
	assertBackup("new")
}
