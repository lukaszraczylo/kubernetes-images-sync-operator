package main

import (
	"net/http"
	"net/http/httptest"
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
