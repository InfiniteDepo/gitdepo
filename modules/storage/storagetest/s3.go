// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

// Package storagetest has storage backends for tests: Azurite (when TEST_AZURITE_URL is set) and a minimal
// in-process S3 server with path-style buckets, single-part PUT (objects of a known size), HEAD, GET, DELETE and
// ListObjectsV2 that keeps each object's storage class and checks no signature.
package storagetest

import (
	"bufio"
	"bytes"
	"encoding/xml"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// Object is a stored object.
type Object struct {
	Data         []byte
	StorageClass string
}

// Server is a fake S3 endpoint.
type Server struct {
	URL *url.URL
	mu  sync.Mutex
	obj map[string]*Object // bucket/key
}

// NewServer starts a fake S3 endpoint, closed when the test ends.
func NewServer(t testing.TB) *Server {
	s := &Server{obj: map[string]*Object{}}
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	s.URL, _ = url.Parse(srv.URL)
	return s
}

// Object returns a stored object, nil if there is none.
func (s *Server) Object(bucket, key string) *Object {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.obj[bucket+"/"+key]
}

// Keys lists the stored keys of a bucket.
func (s *Server) Keys(bucket string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var keys []string
	for k := range s.obj {
		if b, key, _ := strings.Cut(k, "/"); b == bucket {
			keys = append(keys, key)
		}
	}
	slices.Sort(keys)
	return keys
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	bucket, key, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	s.mu.Lock()
	defer s.mu.Unlock()
	if key == "" {
		s.serveBucket(w, r, bucket)
		return
	}
	name := bucket + "/" + key
	switch r.Method {
	case http.MethodPut:
		data, err := readBody(r)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		s.obj[name] = &Object{Data: data, StorageClass: r.Header.Get("X-Amz-Storage-Class")}
		w.Header().Set("ETag", `"fake"`)
	case http.MethodHead, http.MethodGet:
		o := s.obj[name]
		if o == nil {
			w.WriteHeader(http.StatusNotFound)
			if r.Method == http.MethodGet {
				_, _ = io.WriteString(w, `<Error><Code>NoSuchKey</Code><Message>not found</Message></Error>`)
			}
			return
		}
		h := w.Header()
		h.Set("Content-Length", strconv.Itoa(len(o.Data)))
		h.Set("Last-Modified", time.Unix(0, 0).UTC().Format(http.TimeFormat))
		h.Set("ETag", `"fake"`)
		if o.StorageClass != "" && o.StorageClass != "STANDARD" {
			h.Set("X-Amz-Storage-Class", o.StorageClass)
		}
		if r.Method == http.MethodGet {
			_, _ = w.Write(o.Data)
		}
	case http.MethodDelete:
		delete(s.obj, name)
		w.WriteHeader(http.StatusNoContent)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (s *Server) serveBucket(w http.ResponseWriter, r *http.Request, bucket string) {
	q := r.URL.Query()
	switch {
	case r.Method == http.MethodHead:
	case r.Method == http.MethodGet && q.Has("versioning"):
		_, _ = io.WriteString(w, `<VersioningConfiguration xmlns="http://s3.amazonaws.com/doc/2006-03-01/"/>`)
	case r.Method == http.MethodGet && q.Has("location"):
		_, _ = io.WriteString(w, `<LocationConstraint xmlns="http://s3.amazonaws.com/doc/2006-03-01/"/>`)
	case r.Method == http.MethodGet:
		type content struct {
			Key  string
			Size int
		}
		res := struct {
			XMLName  xml.Name `xml:"ListBucketResult"`
			Name     string
			Prefix   string
			KeyCount int
			Contents []content
		}{Name: bucket, Prefix: q.Get("prefix")}
		for k, o := range s.obj {
			if b, key, _ := strings.Cut(k, "/"); b == bucket && strings.HasPrefix(key, res.Prefix) {
				res.Contents = append(res.Contents, content{Key: key, Size: len(o.Data)})
			}
		}
		slices.SortFunc(res.Contents, func(a, b content) int { return strings.Compare(a.Key, b.Key) })
		res.KeyCount = len(res.Contents)
		_ = xml.NewEncoder(w).Encode(res)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

// readBody reads a PUT body, decoding the aws-chunked encoding minio-go uses for streaming signatures and trailers.
func readBody(r *http.Request) ([]byte, error) {
	data, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, err
	}
	if !strings.HasPrefix(r.Header.Get("X-Amz-Content-Sha256"), "STREAMING-") {
		return data, nil
	}
	var out []byte
	br := bufio.NewReader(bytes.NewReader(data))
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			return nil, err
		}
		sizeHex, _, _ := strings.Cut(strings.TrimSpace(line), ";")
		size, err := strconv.ParseInt(sizeHex, 16, 64)
		if err != nil {
			return nil, err
		}
		if size == 0 {
			return out, nil // trailers follow
		}
		chunk := make([]byte, size+2) // with its CRLF
		if _, err := io.ReadFull(br, chunk); err != nil {
			return nil, err
		}
		out = append(out, chunk[:size]...)
	}
}
