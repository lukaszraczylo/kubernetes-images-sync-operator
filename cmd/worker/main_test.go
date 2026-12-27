package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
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

func TestUploadFile(t *testing.T) {
	cases := map[string]struct {
		content  string
		failPart bool
		want     []string
		wantErr  bool
	}{
		"small file":   {"abcd", false, []string{"PUT abcd"}, false},
		"large file":   {"abcdefghij", false, []string{"POST uploads", "PUT 1 abcd", "PUT 2 efgh", "PUT 3 ij", "POST complete"}, false},
		"refused part": {"abcdefghij", true, []string{"POST uploads", "PUT 1 abcd", "DELETE"}, true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			var calls []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				query := r.URL.Query()
				switch {
				case r.Method == http.MethodPost && query.Has("uploads"):
					calls = append(calls, "POST uploads")
					_, _ = w.Write([]byte(`<InitiateMultipartUploadResult><UploadId>id</UploadId></InitiateMultipartUploadResult>`))
				case r.Method == http.MethodPost:
					calls = append(calls, "POST complete")
					_, _ = w.Write([]byte(`<CompleteMultipartUploadResult/>`))
				case r.Method == http.MethodDelete:
					calls = append(calls, "DELETE")
					w.WriteHeader(http.StatusNoContent)
				case query.Has("partNumber"):
					calls = append(calls, "PUT "+query.Get("partNumber")+" "+string(body))
					if tc.failPart {
						w.WriteHeader(http.StatusForbidden)
						return
					}
					w.Header().Set("ETag", `"etag"`)
				default:
					calls = append(calls, "PUT "+string(body))
				}
			}))
			t.Cleanup(server.Close)
			client := s3.New(s3.Options{
				BaseEndpoint:               aws.String(server.URL),
				Region:                     "us-east-1",
				UsePathStyle:               true,
				Credentials:                credentials.NewStaticCredentialsProvider("key", "secret", ""),
				RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired,
			})

			err := uploadFile(context.Background(), client, "bucket", "key", strings.NewReader(tc.content), int64(len(tc.content)), 4)

			if (err != nil) != tc.wantErr {
				t.Fatalf("error = %v, want error %v", err, tc.wantErr)
			}
			if !slices.Equal(calls, tc.want) {
				t.Fatalf("calls = %v, want %v", calls, tc.want)
			}
		})
	}
}
