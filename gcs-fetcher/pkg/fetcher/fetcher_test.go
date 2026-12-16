/*
Copyright 2018 Google, Inc. All rights reserved.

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
package fetcher

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/ioutil"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"google.golang.org/api/googleapi"
)

const (
	maxretries = 3

	successBucket     = "success-bucket"
	sfile1            = "sfile1.js"
	sfile2            = "sfile2.jpg"
	sfile3            = "sfile3"
	goodManifest      = "good-manifest.json"
	malformedManifest = "malformed-manifest.json"

	errorBucket   = "error-bucket"
	efile1        = "efile1"
	efile2        = "efile2"
	efile3        = "efile3"
	efile4        = "efile4"
	errorManifest = "error-manifest.json"
	errorZipfile  = "error-source.zip"

	generation int64 = 12345
)

var (
	zeroTime  = time.Time{}
	errNonNil = errors.New("some-error")

	sfile1Contents = []byte("sfile1-contents-a")
	sfile2Contents = []byte("sfile2-contents-aa")
	sfile3Contents = []byte("sfile3-contents-aaa")

	goodManifestContents = []byte(`{
		"sfile1.js":  {"SourceURL": "gs://success-bucket/sfile1.js", "Sha1Sum": ""},
		"sfile2.jpg": {"SourceURL": "gs://success-bucket/sfile2.jpg", "Sha1Sum": ""},
		"sfile3":     {"SourceURL": "gs://success-bucket/sfile3", "Sha1Sum": ""}
	}`)
	malformedManifestContents = []byte(`{
		"sfile1.js": {"SourceURL": "gs://success-bucket/sfile1.js", "Sha1Sum": ""},
		"sfile2.jpg": {"SourceURL": "gs://succ`)

	errGCSNewReader = fmt.Errorf("instrumented GCS NewReader error")
	errGCSRead      = fmt.Errorf("instrumented GCS Read err")
	errGCSSlowRead  = fmt.Errorf("instrumented GCS slow Read err")
	errRename       = fmt.Errorf("instrumented os.Rename error")
	errChmod        = fmt.Errorf("instrumented os.Chmod error")
	errCreate       = fmt.Errorf("instrumented os.Create error")
	errMkdirAll     = fmt.Errorf("instrumented os.MkdirAll error")
	errOpen         = fmt.Errorf("instrumented os.Open error")
	errGCS403       = fmt.Errorf("instrumented GCS AccessDenied error")
)

type fakeGCSErrorReader struct {
	err   error
	sleep time.Duration
}

func (f fakeGCSErrorReader) Read([]byte) (int, error) {
	time.Sleep(f.sleep)
	return 0, f.err
}

type fakeGCSResponse struct {
	content []byte
	err     error
}

// fakeGCS allows us to simulate errors when interacting with GCS.
type fakeGCS struct {
	t       *testing.T
	objects map[string]fakeGCSResponse

	// gotGenerations records the generation passed to each NewReader call.
	gotGenerations []int64
}

func (f *fakeGCS) NewReader(context context.Context, bucket, object string, gen int64) (io.ReadCloser, error) {
	f.t.Helper()
	f.gotGenerations = append(f.gotGenerations, gen)
	name := formatGCSName(bucket, object, generation)

	response, ok := f.objects[name]
	if !ok {
		f.t.Fatalf("no %q in instrumented responses", name)
		return nil, nil
	}

	if response.err == errGCSNewReader {
		return ioutil.NopCloser(bytes.NewReader([]byte(""))), response.err
	}

	if response.err == errGCS403 {
		message := "<Xml><Code>AccessDenied</Code><Details>some@robot has no access.</Details></Xml>"
		err := &googleapi.Error{
			Code: 403,
			Body: message,
		}
		return ioutil.NopCloser(bytes.NewReader([]byte(""))), err
	}

	if response.err == errGCSRead {
		return ioutil.NopCloser(fakeGCSErrorReader{err: response.err}), nil
	}

	if response.err == errGCSSlowRead {
		return ioutil.NopCloser(fakeGCSErrorReader{sleep: 1 * time.Second}), nil
	}

	if response.err != nil {
		f.t.Fatalf("unexpected error type %v", response.err)
	}

	return ioutil.NopCloser(bytes.NewReader(response.content)), nil
}

// fakeOS raises errors if configures, otherwise simply passes
// through to the normal os package.
type fakeOS struct {
	errorsRename   int
	errorsChmod    int
	errorsCreate   int
	errorsMkdirAll int
	errorsOpen     int
}

func (f *fakeOS) Rename(oldpath, newpath string) error {
	if f.errorsRename > 0 {
		f.errorsRename--
		return errRename
	}
	return os.Rename(oldpath, newpath)
}

func (f *fakeOS) Chmod(name string, mode os.FileMode) error {
	if f.errorsChmod > 0 {
		f.errorsChmod--
		return errChmod
	}
	return os.Chmod(name, mode)
}

func (f *fakeOS) Create(name string) (*os.File, error) {
	if f.errorsCreate > 0 {
		f.errorsCreate--
		return nil, errCreate
	}

	return os.Create(name)
}

func (f *fakeOS) MkdirAll(path string, perm os.FileMode) error {
	if f.errorsMkdirAll > 0 {
		f.errorsMkdirAll--
		return errMkdirAll
	}
	return os.MkdirAll(path, perm)
}

func (f *fakeOS) Open(name string) (*os.File, error) {
	if f.errorsOpen > 0 {
		f.errorsOpen--
		return nil, errOpen
	}
	return os.Open(name)
}

func (*fakeOS) RemoveAll(path string) error {
	return os.RemoveAll(path)
}

type testContext struct {
	gf      *Fetcher
	gcs     *fakeGCS
	os      *fakeOS
	workDir string
}

func buildTestContext(t *testing.T) (tc *testContext, teardown func()) {
	t.Helper()

	// Set up a temp directory for each test so it's easy to clean up.
	workDir, err := ioutil.TempDir("", "fetcher")
	if err != nil {
		t.Fatal(err)
	}

	fakeos := &fakeOS{}

	gcs := &fakeGCS{
		t: t,
		objects: map[string]fakeGCSResponse{
			formatGCSName(successBucket, sfile1, generation):            {content: sfile1Contents},
			formatGCSName(successBucket, sfile2, generation):            {content: sfile2Contents},
			formatGCSName(successBucket, sfile3, generation):            {content: sfile3Contents},
			formatGCSName(errorBucket, efile1, generation):              {err: errGCSNewReader},
			formatGCSName(errorBucket, efile2, generation):              {err: errGCSRead},
			formatGCSName(errorBucket, efile3, generation):              {err: errGCSSlowRead},
			formatGCSName(errorBucket, efile4, generation):              {err: errGCS403},
			formatGCSName(successBucket, goodManifest, generation):      {content: goodManifestContents},
			formatGCSName(successBucket, malformedManifest, generation): {content: malformedManifestContents},
			formatGCSName(errorBucket, errorManifest, generation):       {err: errGCSRead},
		},
	}

	gf := &Fetcher{
		GCS:         gcs,
		OS:          fakeos,
		DestDir:     workDir,
		StagingDir:  filepath.Join(workDir, ".staging/"),
		CreatedDirs: make(map[string]bool),
		Bucket:      successBucket,
		Object:      goodManifest,
		TimeoutGCS:  true,
		WorkerCount: 2,
		Retries:     maxretries,
		Stdout:      os.Stdout,
		Stderr:      os.Stderr,
	}

	return &testContext{
			workDir: workDir,
			os:      fakeos,
			gcs:     gcs,
			gf:      gf,
		},
		func() {
			if err := os.RemoveAll(workDir); err != nil {
				t.Logf("Failed to remove working dir %q, continuing.", workDir)
			}
		}
}

func TestFetchObjectOnceStoresFile(t *testing.T) {
	tc, teardown := buildTestContext(t)
	defer teardown()

	j := job{bucket: successBucket, object: sfile1}
	dest := filepath.Join(tc.workDir, "sfile1.tmp")

	result := tc.gf.fetchObjectOnce(context.Background(), j, dest, make(chan struct{}, 1))

	if result.err != nil {
		t.Errorf("fetchObjectOnce() result.err got %v, want nil", result.err)
	}
	if int(result.size) != len(sfile1Contents) {
		t.Errorf("fetchObjectOnce() result.size got %d, want %d", result.size, len(sfile1Contents))
	}

	got, err := ioutil.ReadFile(dest)
	if err != nil {
		t.Fatalf("ReadFile(%v) got %v, want nil", dest, err)
	}
	if !bytes.Equal(got, sfile1Contents) {
		t.Fatalf("ReadFile(%v) got %v, want %v", dest, got, sfile1Contents)
	}
}

func TestFetchObjectOncePassesGeneration(t *testing.T) {
	for _, gen := range []int64{0, generation} {
		t.Run(fmt.Sprintf("generation_%d", gen), func(t *testing.T) {
			tc, teardown := buildTestContext(t)
			defer teardown()

			j := job{bucket: successBucket, object: sfile1, generation: gen}
			dest := filepath.Join(tc.workDir, "sfile1.tmp")

			result := tc.gf.fetchObjectOnce(context.Background(), j, dest, make(chan struct{}, 1))

			if result.err != nil {
				t.Fatalf("fetchObjectOnce(generation=%d) result.err got %v, want nil", gen, result.err)
			}
			if len(tc.gcs.gotGenerations) != 1 || tc.gcs.gotGenerations[0] != gen {
				t.Errorf("fetchObjectOnce(generation=%d) passed generations %v to GCS.NewReader, want [%d]", gen, tc.gcs.gotGenerations, gen)
			}
		})
	}
}

func TestGCSAccessDenied(t *testing.T) {
	tc, teardown := buildTestContext(t)
	defer teardown()
	j := job{bucket: errorBucket, object: efile4}
	result := tc.gf.fetchObjectOnce(context.Background(), j, filepath.Join(tc.workDir, "efile4.tmp"), make(chan struct{}, 1))
	if result.err == nil {
		t.Fatalf("fetchObjectOnce did not fail, got err=nil, want err!=nil")
	}
	if err, ok := result.err.(*permissionError); ok {
		want := `Access to bucket error-bucket denied. You must grant Storage Object Viewer permission to some@robot. If you are using VPC Service Controls, you must also grant it access to your service perimeter.`
		if err.Error() != want {
			t.Fatalf("incorrect error message, got %q, want %q", err.Error(), want)
		}
	} else {
		t.Fatalf("got err=%q, want permissionError", result.err)
	}
}

func TestFetchObjectOnceFailureModes(t *testing.T) {

	// GCS NewReader failure
	tc, teardown := buildTestContext(t)
	j := job{bucket: errorBucket, object: efile1}
	result := tc.gf.fetchObjectOnce(context.Background(), j, filepath.Join(tc.workDir, "efile1.tmp"), make(chan struct{}, 1))
	if result.err == nil || !strings.HasSuffix(result.err.Error(), errGCSNewReader.Error()) {
		t.Errorf("fetchObjectOnce did not fail correctly, got err=%v, want err=%v", result.err, errGCSNewReader)
	}
	teardown()

	// Failure due to cancellation
	tc, teardown = buildTestContext(t)
	breaker := make(chan struct{}, 1)
	breaker <- struct{}{}
	j = job{bucket: successBucket, object: sfile1}
	result = tc.gf.fetchObjectOnce(context.Background(), j, filepath.Join(tc.workDir, "sfile1.tmp"), breaker)
	if result.err == nil || result.err != errGCSTimeout {
		t.Errorf("fetchObjectOnce did not fail correctly, got err=%v, want err=%v", result.err, errGCSTimeout)
	}
	teardown()

	// os.Create failure
	tc, teardown = buildTestContext(t)
	tc.os.errorsCreate = 1
	j = job{bucket: successBucket, object: sfile1}
	result = tc.gf.fetchObjectOnce(context.Background(), j, filepath.Join(tc.workDir, "sfile1.tmp"), make(chan struct{}, 1))
	if result.err == nil || !strings.HasSuffix(result.err.Error(), errCreate.Error()) {
		t.Errorf("fetchObjectOnce did not fail correctly, got err=%v, want err=%v", result.err, errCreate)
	}
	teardown()

	// GCS Copy failure
	tc, teardown = buildTestContext(t)
	j = job{bucket: errorBucket, object: efile2}
	result = tc.gf.fetchObjectOnce(context.Background(), j, filepath.Join(tc.workDir, "efile2.tmp"), make(chan struct{}, 1))
	if result.err == nil || !strings.HasSuffix(result.err.Error(), errGCSRead.Error()) {
		t.Errorf("fetchObjectOnce did not fail correctly, got err=%v, want err=%v", result.err, errGCSRead)
	}
	teardown()

	// SHA checksum failure
	// TODO(jasonco): Add a SHA checksum failure test
}

func TestFetchObjectOnceWithTimeoutSucceeds(t *testing.T) {
	tc, teardown := buildTestContext(t)
	defer teardown()

	j := job{bucket: successBucket, object: sfile1}
	timeout := 10 * time.Second
	dest := filepath.Join(tc.workDir, "sfile1.tmp")

	n, err := tc.gf.fetchObjectOnceWithTimeout(context.Background(), j, timeout, dest)
	if err != nil || int(n) != len(sfile1Contents) {
		t.Errorf("fetchObjectOnceWithTimeout() got (%v, %v), want (%v, %v)", n, err, nil, len(sfile1Contents))
	}
}

func TestFetchObjectOnceWithTimeoutFailsOnTimeout(t *testing.T) {
	tc, teardown := buildTestContext(t)
	defer teardown()

	j := job{bucket: errorBucket, object: efile3} // efile3 is a slow GCS read
	timeout := 100 * time.Millisecond
	dest := filepath.Join(tc.workDir, "efile3.tmp")

	if _, err := tc.gf.fetchObjectOnceWithTimeout(context.Background(), j, timeout, dest); err == nil {
		t.Errorf("fetchObjectOnceWithTimeout() got err=nil, want err=%v", errGCSTimeout)
	}
}

func TestFetchObjectSucceeds(t *testing.T) {
	tc, teardown := buildTestContext(t)
	defer teardown()

	j := job{bucket: successBucket, object: sfile1, filename: "localfile.txt"}
	report := tc.gf.fetchObject(context.Background(), j)

	if report.job != j {
		t.Errorf("report.job got %v, want %v", report.job, j)
	}
	if !report.success {
		t.Errorf("report.success got false, want true")
	}
	if report.err != nil {
		t.Errorf("report.err got %v, want nil", report.err)
	}
	if report.started == zeroTime {
		t.Errorf("report.started got %v, want report.started > %v", report.started, zeroTime)
	}
	if report.completed == zeroTime {
		t.Errorf("report.completed got %v, want report.completed > %v", report.completed, zeroTime)
	}
	if int(report.size) != len(sfile1Contents) {
		t.Errorf("report.size got %v, want %v", report.size, len(sfile1Contents))
	}
	if report.finalname == "" {
		t.Errorf("report.finalname got empty string, want non-empty string")
	}
	if len(report.attempts) != 1 {
		t.Fatalf("len(report.attempts) got %d, want 1", len(report.attempts))
	}

	attempt := report.attempts[0]
	if attempt.started == zeroTime {
		t.Errorf("attempt.started got %v, want attempt.started > %v", attempt.started, zeroTime)
	}
	if attempt.duration == 0 {
		t.Errorf("attempt.duration got %v, want attempt.duration>0", attempt.duration)
	}
	if attempt.err != nil {
		t.Errorf("attempt.err got %v, want nil", attempt.err)
	}

	got, err := ioutil.ReadFile(report.finalname)
	if err != nil {
		t.Fatalf("ReadFile(%v) got %v, want nil", report.finalname, err)
	}
	if !bytes.Equal(got, sfile1Contents) {
		t.Fatalf("ReadFile(%v) got %v, want %v", report.finalname, got, sfile1Contents)
	}
}

func TestFetchObjectRetriesUntilSuccess(t *testing.T) {
	tc, teardown := buildTestContext(t)
	defer teardown()
	tc.os.errorsCreate = 1 // first create fails, second succeeds

	j := job{bucket: successBucket, object: sfile1, filename: "localhost.txt"}
	report := tc.gf.fetchObject(context.Background(), j)

	if !report.success {
		t.Errorf("report.success got false, want true")
	}
	if report.err != nil {
		t.Errorf("report.err got %v, want nil", report.err)
	}

	if len(report.attempts) != 2 {
		t.Fatalf("len(report.attempts) got %d, want 2", len(report.attempts))
	}

	attempt1 := report.attempts[0]
	if attempt1.err == nil {
		t.Errorf("attempt.err got %v, want non-nil", attempt1.err)
	}

	attempt2 := report.attempts[1]
	if attempt2.err != nil {
		t.Errorf("attempt.err got %v, want nil", attempt2.err)
	}

	got, err := ioutil.ReadFile(report.finalname)
	if err != nil {
		t.Fatalf("ReadFile(%v) got %v, want nil", report.finalname, err)
	}
	if !bytes.Equal(got, sfile1Contents) {
		t.Fatalf("ReadFile(%v) got %v, want %v", report.finalname, got, sfile1Contents)
	}
}

func TestFetchObjectRetriesMaxTimes(t *testing.T) {
	tc, teardown := buildTestContext(t)
	defer teardown()
	tc.os.errorsCreate = maxretries + 1 // create continually fails until max reached

	filename := "localfile.txt"
	j := job{bucket: successBucket, object: sfile1, filename: filename}

	report := tc.gf.fetchObject(context.Background(), j)

	if report.success {
		t.Errorf("report.success got true, want false")
	}
	if report.err == nil {
		t.Errorf("report.err got %v, want non-nil", report.err)
	}
	if report.finalname != "" {
		t.Errorf("report.finalname got %v want empty string", report.finalname)
	}
	if len(report.attempts) != maxretries+1 {
		t.Fatalf("len(report.attempts) got %d, want %d", len(report.attempts), maxretries+1)
	}

	last := report.attempts[len(report.attempts)-1]
	if last.err == nil {
		t.Errorf("attempt.err got %v, want non-nil", last.err)
	}

	localfile := filepath.Join(tc.gf.DestDir, filename)
	if _, err := os.Stat(localfile); !os.IsNotExist(err) {
		t.Errorf("file %q exists, want not exists", localfile)
	}
}

func TestFetchObjectRetriesOnFolderCreationError(t *testing.T) {
	tc, teardown := buildTestContext(t)
	defer teardown()
	tc.os.errorsMkdirAll = 1

	j := job{bucket: successBucket, object: sfile1, filename: "localfile.txt"}
	report := tc.gf.fetchObject(context.Background(), j)

	if !report.success {
		t.Errorf("report.success got false, want true")
	}
	if report.err != nil {
		t.Errorf("report.err got %v, want nil", report.err)
	}

	if len(report.attempts) != 2 {
		t.Fatalf("len(report.attempts) got %d, want 2", len(report.attempts))
	}
	first := report.attempts[0]
	if first.err == nil || !strings.Contains(first.err.Error(), errMkdirAll.Error()) {
		t.Errorf("attempt.err got %v, want Contains(%v)", first.err, errMkdirAll)
	}

	got, err := ioutil.ReadFile(report.finalname)
	if err != nil {
		t.Fatalf("ReadFile(%v) got %v, want nil", report.finalname, err)
	}
	if !bytes.Equal(got, sfile1Contents) {
		t.Fatalf("ReadFile(%v) got %v, want %v", report.finalname, got, sfile1Contents)
	}
}

func TestFetchObjectRetriesOnFetchFail(t *testing.T) {
	tc, teardown := buildTestContext(t)
	defer teardown()
	tc.os.errorsCreate = 1 // Invoked when fetching the file.

	j := job{bucket: successBucket, object: sfile1, filename: "localfile.txt"}
	report := tc.gf.fetchObject(context.Background(), j)

	if !report.success {
		t.Errorf("report.success got false, want true")
	}
	if report.err != nil {
		t.Errorf("report.err got %v, want nil", report.err)
	}

	if len(report.attempts) != 2 {
		t.Fatalf("len(report.attempts) got %d, want 2", len(report.attempts))
	}
	first := report.attempts[0]
	if first.err == nil || !strings.Contains(first.err.Error(), errCreate.Error()) {
		t.Errorf("attempt.err got %v, want Contains(%v)", first.err, errCreate)
	}

	got, err := ioutil.ReadFile(report.finalname)
	if err != nil {
		t.Fatalf("ReadFile(%v) got %v, want nil", report.finalname, err)
	}
	if !bytes.Equal(got, sfile1Contents) {
		t.Fatalf("ReadFile(%v) got %v, want %v", report.finalname, got, sfile1Contents)
	}
}

func TestFetchObjectRetriesOnRenameFailure(t *testing.T) {
	tc, teardown := buildTestContext(t)
	defer teardown()
	tc.os.errorsRename = 1

	j := job{bucket: successBucket, object: sfile1, filename: "localfile.txt"}
	report := tc.gf.fetchObject(context.Background(), j)

	if !report.success {
		t.Errorf("report.success got false, want true")
	}
	if report.err != nil {
		t.Errorf("report.err got %v, want nil", report.err)
	}

	if len(report.attempts) != 2 {
		t.Fatalf("len(report.attempts) got %d, want 2", len(report.attempts))
	}
	first := report.attempts[0]
	if first.err == nil || !strings.Contains(first.err.Error(), errRename.Error()) {
		t.Errorf("attempt.err got %v, want Contains(%v)", first.err, errRename)
	}

	got, err := ioutil.ReadFile(report.finalname)
	if err != nil {
		t.Fatalf("ReadFile(%v) got %v, want nil", report.finalname, err)
	}
	if !bytes.Equal(got, sfile1Contents) {
		t.Fatalf("ReadFile(%v) got %v, want %v", report.finalname, got, sfile1Contents)
	}
}

func TestFetchObjectRetriesOnChmodFailure(t *testing.T) {
	tc, teardown := buildTestContext(t)
	defer teardown()
	tc.os.errorsChmod = 1

	j := job{bucket: successBucket, object: sfile1, filename: "localfile.txt"}
	report := tc.gf.fetchObject(context.Background(), j)

	if !report.success {
		t.Errorf("report.success got false, want true")
	}
	if report.err != nil {
		t.Errorf("report.err got %v, want nil", report.err)
	}

	if len(report.attempts) != 2 {
		t.Fatalf("len(report.attempts) got %d, want 2", len(report.attempts))
	}
	first := report.attempts[0]
	if first.err == nil || !strings.Contains(first.err.Error(), errChmod.Error()) {
		t.Errorf("attempt.err got %v, want Contains(%v)", first.err, errChmod)
	}

	got, err := ioutil.ReadFile(report.finalname)
	if err != nil {
		t.Fatalf("ReadFile(%v) got %v, want nil", report.finalname, err)
	}
	if !bytes.Equal(got, sfile1Contents) {
		t.Fatalf("ReadFile(%v) got %v, want %v", report.finalname, got, sfile1Contents)
	}
}

func TestDoWork(t *testing.T) {
	tc, teardown := buildTestContext(t)
	defer teardown()

	files := []string{sfile1, sfile2, sfile3}
	sort.Strings(files)

	// Add n jobs
	todo := make(chan job, len(files))
	results := make(chan jobReport, len(files))
	for i, file := range files {
		todo <- job{bucket: successBucket, object: file, filename: fmt.Sprintf("sfile-%d", i)}
	}

	// Process the jobs
	go tc.gf.doWork(context.Background(), todo, results)

	// Get n reports
	var gotFiles []string
	for range files {
		report := <-results
		if report.err != nil {
			t.Errorf("file %q: report.err got %v, want nil", report.job.filename, report.err)
		}
		if _, err := os.Stat(report.finalname); os.IsNotExist(err) {
			t.Errorf("file %q: does not exist, but it should exist", report.finalname)
		}
		gotFiles = append(gotFiles, report.job.object)
	}

	// Ensure there is nothing more in the results channel
	select {
	case report, ok := <-results:
		if ok {
			t.Errorf("unexpected report found on channel: %v", report)
		} else {
			close(todo)
		}
	default:
	}
	close(results)

	sort.Strings(gotFiles)
	if !reflect.DeepEqual(gotFiles, files) {
		t.Fatalf("processJobs files got %v, want %v", gotFiles, files)
	}
}

func TestProcessJobs(t *testing.T) {
	tc, teardown := buildTestContext(t)
	defer teardown()
	tc.os.errorsCreate = 1 // Provoke one retry

	jobs := []job{
		{bucket: successBucket, object: sfile1, filename: "sfile1"},
		{bucket: successBucket, object: sfile2, filename: "sfile2"},
		{bucket: successBucket, object: sfile3, filename: "sfile3"},
	}

	stats := tc.gf.processJobs(context.Background(), jobs)

	if !stats.success {
		t.Errorf("processJobs() stats.success got false, want true")
	}
	if len(stats.errs) != 0 {
		t.Errorf("processJobs() stats.errs got %v, want {}", stats.errs)
	}
	if stats.files != len(jobs) {
		t.Errorf("processJobs stats.files got %d, want %d", stats.files, len(jobs))
	}

	wantSize := len(sfile1Contents) + len(sfile2Contents) + len(sfile3Contents)
	if int(stats.size) != wantSize {
		t.Errorf("processJobs() stats.size got %d, want %d", stats.size, wantSize)
	}
	if stats.retries != 1 {
		t.Errorf("processJobs() stats.retries got %d, want 1", stats.retries)
	}
}

func TestFetchFromManifestPermissionDenied(t *testing.T) {
	if os.Getenv("subprocess") == "1" {
		tc, teardown := buildTestContext(t)
		defer teardown()

		tc.gf.Bucket = errorBucket
		tc.gf.Object = efile4

		tc.gf.fetchFromManifest(context.Background())
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestFetchFromManifestPermissionDenied$")
	cmd.Env = append(os.Environ(), "subprocess=1")
	err := cmd.Run()
	if err == nil {
		t.Fatal("fetchFromManifest() unexpectedly exited with success")
	}
	exitError, ok := err.(*exec.ExitError)
	if !ok {
		t.Fatal("fetchFromManifest() unexpectedly exited with unknown error")
	}
	exitCode := exitError.ExitCode()
	if exitCode != permissionDeniedExitStatus {
		t.Fatalf("fetchFromManifest() exited with wrong status, got %v, want %v", exitCode, permissionDeniedExitStatus)
	}
}

func TestFetchFromZipPermissionDenied(t *testing.T) {
	if os.Getenv("subprocess") == "1" {
		tc, teardown := buildTestContext(t)
		defer teardown()

		tc.gf.Bucket = errorBucket
		tc.gf.Object = efile4

		tc.gf.fetchFromZip(context.Background())
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestFetchFromZipPermissionDenied$")
	cmd.Env = append(os.Environ(), "subprocess=1")
	err := cmd.Run()
	if err == nil {
		t.Fatal("fetchFromZip() unexpectedly exited with success")
	}
	exitError, ok := err.(*exec.ExitError)
	if !ok {
		t.Fatal("fetchFromZip() unexpectedly exited with unknown error")
	}
	exitCode := exitError.ExitCode()
	if exitCode != permissionDeniedExitStatus {
		t.Fatalf("fetchFromZip() exited with wrong status, got %v, want %v", exitCode, permissionDeniedExitStatus)
	}
}

func TestFetchFromTarGzPermissionDenied(t *testing.T) {
	if os.Getenv("subprocess") == "1" {
		tc, teardown := buildTestContext(t)
		defer teardown()

		tc.gf.Bucket = errorBucket
		tc.gf.Object = efile4

		tc.gf.fetchFromTarGz(context.Background())
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestFetchFromTarGzPermissionDenied$")
	cmd.Env = append(os.Environ(), "subprocess=1")
	err := cmd.Run()
	if err == nil {
		t.Fatal("fetchFromTarGz() unexpectedly exited with success")
	}
	exitError, ok := err.(*exec.ExitError)
	if !ok {
		t.Fatal("fetchFromTarGz() unexpectedly exited with unknown error")
	}
	exitCode := exitError.ExitCode()
	if exitCode != permissionDeniedExitStatus {
		t.Fatalf("fetchFromTarGz() exited with wrong status, got %v, want %v", exitCode, permissionDeniedExitStatus)
	}
}

func TestFetchFromManifestSuccess(t *testing.T) {
	tc, teardown := buildTestContext(t)
	defer teardown()

	tc.gf.Bucket = successBucket
	tc.gf.Object = goodManifest

	err := tc.gf.fetchFromManifest(context.Background())
	if err != nil {
		t.Errorf("fetchFromManifest() got %v, want nil", err)
	}

	// Check that enough files are present
	infos, err := ioutil.ReadDir(tc.gf.DestDir)
	if err != nil {
		t.Fatalf("ReadDir(%v) err = %v, want nil", tc.gf.DestDir, err)
	}
	if len(infos) != 3 {
		t.Errorf("ReadDir(%v) len(fileinfos)=%v, want 4", tc.gf.DestDir, len(infos))
	}
}

func TestFetchFromManifestManifestFetchFailed(t *testing.T) {
	tc, teardown := buildTestContext(t)
	defer teardown()

	tc.gf.Bucket = errorBucket
	tc.gf.Object = errorManifest

	err := tc.gf.fetchFromManifest(context.Background())
	if err == nil || !strings.Contains(err.Error(), errGCSRead.Error()) {
		t.Errorf("fetchFromManifest() err=%v, want contains %v", err, errGCSRead)
	}
}

func TestFetchFromManifestManifestJSONDeserializtionFailed(t *testing.T) {
	tc, teardown := buildTestContext(t)
	defer teardown()

	tc.gf.Bucket = successBucket
	tc.gf.Object = malformedManifest

	wantErrStr := "decoding JSON from manifest file"
	err := tc.gf.fetchFromManifest(context.Background())
	if err == nil || !strings.Contains(err.Error(), wantErrStr) {
		t.Errorf("fetchFromManifest() err=%v, want contains %q", err, wantErrStr)
	}
}

func TestFetchFromManifestManifestFileReadFailed(t *testing.T) {
	tc, teardown := buildTestContext(t)
	defer teardown()
	tc.os.errorsOpen = 1 // Error returned when trying to open the downloaded manifest file

	err := tc.gf.fetchFromManifest(context.Background())
	if err == nil || !strings.Contains(err.Error(), errOpen.Error()) {
		t.Errorf("fetchFromManifest() err=%v, want contains %v", err, errOpen)
	}
}

func TestTimeout(t *testing.T) {
	tests := []struct {
		filename string
		retrynum int
		want     time.Duration
	}{
		{"source.js", 0, sourceTimeout[0]},
		{"source.js", 1, sourceTimeout[1]},
		{"source.js", 2, defaultTimeout},
		{"not-source.mpg", 0, notSourceTimeout[0]},
		{"not-source.mpg", 1, notSourceTimeout[1]},
		{"not-source.mpg", 2, defaultTimeout},
		{"no-extension", 0, notSourceTimeout[0]},
		{"no-extension", 1, notSourceTimeout[1]},
		{"no-extension", 2, defaultTimeout},
	}
	tc, teardown := buildTestContext(t)
	defer teardown()
	for _, test := range tests {
		got := tc.gf.timeout(test.filename, test.retrynum)
		if got != test.want {
			t.Errorf("getTimeout(%v, %v) got %v, want %v", test.filename, test.retrynum, got, test.want)
		}
	}
}

func TestUnzip(t *testing.T) {
	type zipEntry struct {
		name    string
		content string
		mode    os.FileMode
		modeStr string // Used later for comparison to avoid extended attributes introduced by zip package.
	}

	tests := []struct {
		name    string
		entries []zipEntry
	}{
		{
			name: "empty zip",
		},
		{
			name: "single file",
			entries: []zipEntry{
				{name: "file.txt", content: "file.txt content", mode: 0644},
			},
		},
		{
			name: "multiple files",
			entries: []zipEntry{
				{name: "file.txt", content: "file.txt content", mode: 0644},
				{name: "another/", mode: 0755},
				{name: "another/file.txt", content: "another file-2.txt content", mode: 0644},
			},
		},
		{
			name: "single directory",
			entries: []zipEntry{
				{name: "directory/", mode: 0755},
			},
		},
		{
			name: "multiple directories",
			entries: []zipEntry{
				{name: "some/", mode: 0755},
				{name: "some/directory/", mode: 0755},
			},
		},
		{
			name: "complex",
			entries: []zipEntry{
				{name: "file.txt", content: "file.txt content", mode: 0644},
				{name: "some/", mode: 0755},
				{name: "some/directory/", mode: 0755},
				{name: "some/directory/file.txt", content: "another file-2.txt content", mode: 0644},
				{name: "some/other-directory/", mode: 0755},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tmp, err := ioutil.TempDir("", "gcs-fetcher-unzip-")
			if err != nil {
				t.Fatalf("Creating temp dir: %v", err)
			}
			defer func() {
				if err := os.RemoveAll(tmp); err != nil {
					t.Fatalf("Removing temp dir %s: %v", tmp, err)
				}
			}()

			// Create a zipfile.
			want := make(map[string]zipEntry)
			zipfile := filepath.Join(tmp, "source.zip")
			outfile, err := os.OpenFile(zipfile, os.O_WRONLY|os.O_CREATE, 0666)
			if err != nil {
				t.Fatalf("Creating zipfile: %v", err)
			}
			writer := zip.NewWriter(outfile)
			for _, entry := range tc.entries {
				fh := &zip.FileHeader{Name: entry.name}

				m := entry.mode
				if strings.HasSuffix(entry.name, "/") {
					m = m + os.ModeDir
				}
				fh.SetMode(m)

				want[entry.name] = zipEntry{name: entry.name, content: entry.content, modeStr: m.String()}

				f, err := writer.CreateHeader(fh)
				if err != nil {
					t.Fatalf("Creating entry %s in zipfile: %v", entry.name, err)
				}

				if entry.content == "" {
					continue
				}

				if _, err = f.Write([]byte(entry.content)); err != nil {
					t.Fatalf("Writing content for file %s in zipfile: %v", entry.name, err)
				}
			}
			if err := writer.Close(); err != nil {
				t.Fatalf("Closing zipfile: %v", err)
			}

			// Create an unzip directory.
			dest := filepath.Join(tmp, "unzip")
			if err := os.MkdirAll(dest, 0777); err != nil {
				t.Fatalf("Creating unzip dir: %v", err)
			}

			// Unzip the archive (this is the function under test).
			_, err = unzip(zipfile, dest)

			// Walk the unzip folder and store the unzipped results for comparison.
			got := make(map[string]zipEntry)
			err = filepath.Walk(dest, func(path string, info os.FileInfo, err error) error {
				if err != nil {
					return err
				}

				// Skip the root directory.
				if path == dest {
					return nil
				}

				e := zipEntry{name: strings.TrimPrefix(path, dest+"/"), modeStr: info.Mode().String()}

				if info.IsDir() {
					e.name = e.name + "/"
				} else {
					// Read the file contents.
					b, err := ioutil.ReadFile(path)
					if err != nil {
						return fmt.Errorf("reading file %s: %v", path, err)
					}
					e.content = string(b)
				}

				got[e.name] = e
				return nil
			})
			if err != nil {
				t.Fatalf("walking unzip folder %s: %v", dest, err)
			}

			if !reflect.DeepEqual(got, want) {
				t.Errorf("unzipped files do not match, got %#v, want %#v", got, want)
			}
		})
	}
}

// specialModeBits are the mode bits that must never be propagated from an
// untrusted archive to the file system.
const specialModeBits = os.ModeSetuid | os.ModeSetgid | os.ModeSticky

// archiveEntry describes a file or directory (name ends with "/") to put in a
// test archive.
type archiveEntry struct {
	name    string
	content string
	mode    os.FileMode
}

// writeZip creates a zip archive at zipfile containing entries.
func writeZip(t *testing.T, zipfile string, entries []archiveEntry) {
	t.Helper()
	outfile, err := os.Create(zipfile)
	if err != nil {
		t.Fatalf("Creating zipfile: %v", err)
	}
	writer := zip.NewWriter(outfile)
	for _, entry := range entries {
		fh := &zip.FileHeader{Name: entry.name}
		m := entry.mode
		if strings.HasSuffix(entry.name, "/") {
			m |= os.ModeDir
		}
		fh.SetMode(m)
		f, err := writer.CreateHeader(fh)
		if err != nil {
			t.Fatalf("Creating entry %s in zipfile: %v", entry.name, err)
		}
		if _, err := f.Write([]byte(entry.content)); err != nil {
			t.Fatalf("Writing content for file %s in zipfile: %v", entry.name, err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("Closing zip writer: %v", err)
	}
	if err := outfile.Close(); err != nil {
		t.Fatalf("Closing zipfile: %v", err)
	}
}

// tarGz returns the bytes of a .tar.gz archive containing entries.
func tarGz(t *testing.T, entries []archiveEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gzw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gzw)
	for _, entry := range entries {
		mode := int64(entry.mode.Perm())
		if entry.mode&os.ModeSetuid != 0 {
			mode |= 04000
		}
		if entry.mode&os.ModeSetgid != 0 {
			mode |= 02000
		}
		if entry.mode&os.ModeSticky != 0 {
			mode |= 01000
		}
		h := &tar.Header{Name: entry.name, Mode: mode, Typeflag: tar.TypeReg, Size: int64(len(entry.content))}
		if strings.HasSuffix(entry.name, "/") {
			h.Typeflag = tar.TypeDir
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatalf("Writing header for %s in tarfile: %v", entry.name, err)
		}
		if _, err := tw.Write([]byte(entry.content)); err != nil {
			t.Fatalf("Writing content for %s in tarfile: %v", entry.name, err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("Closing tar writer: %v", err)
	}
	if err := gzw.Close(); err != nil {
		t.Fatalf("Closing gzip writer: %v", err)
	}
	return buf.Bytes()
}

// checkNoSpecialModeBits fails the test if path is missing, is not executable
// by its owner, or has any of the setuid, setgid or sticky bits set.
func checkNoSpecialModeBits(t *testing.T, path string) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Errorf("Stat(%v) got %v, want nil", path, err)
		return
	}
	if got := info.Mode() & specialModeBits; got != 0 {
		t.Errorf("%v has mode %v, want none of the setuid, setgid or sticky bits", path, info.Mode())
	}
	if info.Mode().Perm()&0700 != 0700 {
		t.Errorf("%v has mode %v, want the owner permission bits to be preserved", path, info.Mode())
	}
}

func TestSafeJoin(t *testing.T) {
	tests := []struct {
		base string
		name string
		want string // Empty if an error is expected.
	}{
		{base: "/workspace", name: "file.txt", want: "/workspace/file.txt"},
		{base: "/workspace", name: "some/dir/file.txt", want: "/workspace/some/dir/file.txt"},
		{base: "/workspace", name: "./file.txt", want: "/workspace/file.txt"},
		{base: "/workspace", name: "some/../file.txt", want: "/workspace/file.txt"},
		{base: "/workspace", name: "..file.txt", want: "/workspace/..file.txt"},
		{base: "/workspace", name: "some/..", want: "/workspace"},
		{base: "/workspace/", name: "file.txt", want: "/workspace/file.txt"},
		{base: "relative/dir", name: "file.txt", want: "relative/dir/file.txt"},
		{base: "", name: "file.txt", want: "file.txt"},
		// An absolute name is rooted at a non-empty base, so it stays inside.
		{base: "/workspace", name: "/etc/passwd", want: "/workspace/etc/passwd"},

		{base: "/workspace", name: ".."},
		{base: "/workspace", name: "../file.txt"},
		{base: "/workspace", name: "../../etc/passwd"},
		{base: "/workspace", name: "some/../../file.txt"},
		// Shares a string prefix with base, but is a sibling directory.
		{base: "/workspace", name: "../workspace-other/file.txt"},
		{base: "relative/dir", name: "../file.txt"},
		{base: "", name: "../file.txt"},
		// With an empty base, an absolute name is not rooted anywhere.
		{base: "", name: "/etc/passwd"},
	}
	for _, test := range tests {
		got, err := safeJoin(test.base, test.name)
		if test.want == "" {
			if err == nil {
				t.Errorf("safeJoin(%q, %q) got (%q, nil), want an error", test.base, test.name, got)
			}
			continue
		}
		if err != nil || got != test.want {
			t.Errorf("safeJoin(%q, %q) got (%q, %v), want (%q, nil)", test.base, test.name, got, err, test.want)
		}
	}
}

func TestFetchObjectRejectsPathTraversal(t *testing.T) {
	escapingObject := "some/../../escaped"

	tests := []struct {
		name string
		job  job
	}{
		{
			name: "filename escapes destination dir",
			job:  job{bucket: successBucket, object: sfile1, filename: "../escaped.txt"},
		},
		{
			name: "object escapes staging dir",
			job:  job{bucket: successBucket, object: escapingObject, filename: "localfile.txt"},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			tc, teardown := buildTestContext(t)
			defer teardown()
			tc.gf.DestDir = filepath.Join(tc.workDir, "dest")
			tc.gcs.objects[formatGCSName(successBucket, escapingObject, generation)] = fakeGCSResponse{content: sfile1Contents}

			report := tc.gf.fetchObject(context.Background(), test.job)

			if report.success {
				t.Errorf("report.success got true, want false")
			}
			if report.err == nil || !strings.Contains(report.err.Error(), "illegal path") {
				t.Errorf("report.err got %v, want contains %q", report.err, "illegal path")
			}
			// A path traversal can never succeed, so it must not be retried.
			if len(report.attempts) != 1 {
				t.Errorf("len(report.attempts) got %d, want 1", len(report.attempts))
			}

			// Only the (possibly not yet created) destination and staging
			// directories may exist; nothing may be written next to them.
			infos, err := ioutil.ReadDir(tc.workDir)
			if err != nil {
				t.Fatalf("ReadDir(%v) err = %v, want nil", tc.workDir, err)
			}
			for _, info := range infos {
				if info.Name() != "dest" && info.Name() != ".staging" {
					t.Errorf("found %q in %v, want nothing outside of the destination and staging dirs", info.Name(), tc.workDir)
				}
			}
		})
	}
}

func TestFetchFromManifestRejectsPathTraversal(t *testing.T) {
	tc, teardown := buildTestContext(t)
	defer teardown()

	manifest := "traversal-manifest.json"
	tc.gcs.objects[formatGCSName(successBucket, manifest, generation)] = fakeGCSResponse{content: []byte(`{
		"sfile1.js":     {"SourceURL": "gs://success-bucket/sfile1.js", "Sha1Sum": ""},
		"../escaped.js": {"SourceURL": "gs://success-bucket/sfile2.jpg", "Sha1Sum": ""}
	}`)}
	tc.gf.DestDir = filepath.Join(tc.workDir, "dest")
	tc.gf.Object = manifest

	wantErrStr := "illegal path"
	err := tc.gf.fetchFromManifest(context.Background())
	if err == nil || !strings.Contains(err.Error(), wantErrStr) {
		t.Errorf("fetchFromManifest() err=%v, want contains %q", err, wantErrStr)
	}

	escaped := filepath.Join(tc.workDir, "escaped.js")
	if _, err := os.Stat(escaped); !os.IsNotExist(err) {
		t.Errorf("file %q exists, want not exists", escaped)
	}
	// The manifest is rejected as a whole, so the valid entry is not fetched.
	valid := filepath.Join(tc.gf.DestDir, "sfile1.js")
	if _, err := os.Stat(valid); !os.IsNotExist(err) {
		t.Errorf("file %q exists, want not exists", valid)
	}
}

func TestFetchFromTarGz(t *testing.T) {
	tc, teardown := buildTestContext(t)
	defer teardown()

	tgz := "source.tgz"
	tc.gcs.objects[formatGCSName(successBucket, tgz, generation)] = fakeGCSResponse{content: tarGz(t, []archiveEntry{
		{name: "bin/", mode: 0755 | os.ModeSticky},
		{name: "bin/tool", content: "tool content", mode: 0755 | os.ModeSetuid | os.ModeSetgid},
		// Unless running as root, the kernel clears the setuid and setgid bits
		// of a file when it is written to, so also check an empty file.
		{name: "bin/empty", mode: 0755 | os.ModeSetuid | os.ModeSetgid},
	})}
	tc.gf.DestDir = filepath.Join(tc.workDir, "dest")
	if err := os.MkdirAll(tc.gf.DestDir, 0777); err != nil {
		t.Fatalf("Creating dest dir: %v", err)
	}
	tc.gf.Object = tgz

	if err := tc.gf.fetchFromTarGz(context.Background()); err != nil {
		t.Fatalf("fetchFromTarGz() got %v, want nil", err)
	}

	tool := filepath.Join(tc.gf.DestDir, "bin", "tool")
	got, err := ioutil.ReadFile(tool)
	if err != nil {
		t.Fatalf("ReadFile(%v) got %v, want nil", tool, err)
	}
	if want := "tool content"; string(got) != want {
		t.Errorf("ReadFile(%v) got %q, want %q", tool, got, want)
	}
	checkNoSpecialModeBits(t, filepath.Join(tc.gf.DestDir, "bin"))
	checkNoSpecialModeBits(t, tool)
	checkNoSpecialModeBits(t, filepath.Join(tc.gf.DestDir, "bin", "empty"))
}

func TestFetchFromTarGzRejectsPathTraversal(t *testing.T) {
	tests := []struct {
		name    string
		entry   archiveEntry
		escaped string // Relative to the parent of the destination dir.
	}{
		{name: "file", entry: archiveEntry{name: "../escaped.txt", content: "escaped", mode: 0644}, escaped: "escaped.txt"},
		{name: "nested file", entry: archiveEntry{name: "some/../../escaped.txt", content: "escaped", mode: 0644}, escaped: "escaped.txt"},
		{name: "directory", entry: archiveEntry{name: "../escaped/", mode: 0755}, escaped: "escaped"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			tc, teardown := buildTestContext(t)
			defer teardown()

			tgz := "source.tgz"
			tc.gcs.objects[formatGCSName(successBucket, tgz, generation)] = fakeGCSResponse{content: tarGz(t, []archiveEntry{test.entry})}
			tc.gf.DestDir = filepath.Join(tc.workDir, "dest")
			if err := os.MkdirAll(tc.gf.DestDir, 0777); err != nil {
				t.Fatalf("Creating dest dir: %v", err)
			}
			tc.gf.Object = tgz

			wantErrStr := "illegal path"
			err := tc.gf.fetchFromTarGz(context.Background())
			if err == nil || !strings.Contains(err.Error(), wantErrStr) {
				t.Errorf("fetchFromTarGz() err=%v, want contains %q", err, wantErrStr)
			}
			escaped := filepath.Join(tc.workDir, test.escaped)
			if _, err := os.Stat(escaped); !os.IsNotExist(err) {
				t.Errorf("%q exists, want not exists", escaped)
			}
		})
	}
}

func TestUnzipRejectsPathTraversal(t *testing.T) {
	tests := []struct {
		name    string
		entry   archiveEntry
		escaped string // Relative to the parent of the unzip dir.
	}{
		{name: "file", entry: archiveEntry{name: "../escaped.txt", content: "escaped", mode: 0644}, escaped: "escaped.txt"},
		{name: "nested file", entry: archiveEntry{name: "some/../../escaped.txt", content: "escaped", mode: 0644}, escaped: "escaped.txt"},
		{name: "directory", entry: archiveEntry{name: "../escaped/", mode: 0755}, escaped: "escaped"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			tmp := t.TempDir()
			zipfile := filepath.Join(tmp, "source.zip")
			writeZip(t, zipfile, []archiveEntry{test.entry})
			dest := filepath.Join(tmp, "unzip")
			if err := os.MkdirAll(dest, 0777); err != nil {
				t.Fatalf("Creating unzip dir: %v", err)
			}

			wantErrStr := "illegal path"
			_, err := unzip(zipfile, dest)
			if err == nil || !strings.Contains(err.Error(), wantErrStr) {
				t.Errorf("unzip() err=%v, want contains %q", err, wantErrStr)
			}
			escaped := filepath.Join(tmp, test.escaped)
			if _, err := os.Stat(escaped); !os.IsNotExist(err) {
				t.Errorf("%q exists, want not exists", escaped)
			}
		})
	}
}

func TestUnzipStripsSpecialModeBits(t *testing.T) {
	tmp := t.TempDir()
	zipfile := filepath.Join(tmp, "source.zip")
	writeZip(t, zipfile, []archiveEntry{
		// This directory is created when its entry is extracted.
		{name: "bin/", mode: 0755 | os.ModeSticky},
		{name: "bin/tool", content: "tool content", mode: 0755 | os.ModeSetuid | os.ModeSetgid},
		// Unless running as root, the kernel clears the setuid and setgid bits
		// of a file when it is written to, so also check an empty file.
		{name: "bin/empty", mode: 0755 | os.ModeSetuid | os.ModeSetgid},
		// This directory is created as the parent of a file, and only gets its
		// mode from its own entry afterwards.
		{name: "lib/tool", content: "tool content", mode: 0755 | os.ModeSetuid | os.ModeSetgid},
		{name: "lib/", mode: 0755 | os.ModeSetgid | os.ModeSticky},
	})
	dest := filepath.Join(tmp, "unzip")
	if err := os.MkdirAll(dest, 0777); err != nil {
		t.Fatalf("Creating unzip dir: %v", err)
	}

	if _, err := unzip(zipfile, dest); err != nil {
		t.Fatalf("unzip() got %v, want nil", err)
	}

	for _, name := range []string{"bin", "bin/tool", "bin/empty", "lib", "lib/tool"} {
		checkNoSpecialModeBits(t, filepath.Join(dest, name))
	}
}
