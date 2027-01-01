// Copyright 2027 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package git

import (
	"errors"
	"io"
)

// WriteObjects writes to w, for ReadObjects, which of ids the repository has: for each in turn "1" if it names an
// object (see IsReferenceExist: a full or an abbreviated ID), "0" if not, then a newline, which tells a whole answer
// from a cut one.
func (repo *Repository) WriteObjects(ids []string, w io.Writer) error {
	out := make([]byte, len(ids)+1)
	for i, id := range ids {
		out[i] = '0'
		if repo.IsReferenceExist(id) {
			out[i] = '1'
		}
	}
	out[len(ids)] = '\n'
	_, err := w.Write(out)
	return err
}

// ReadObjects reads what WriteObjects wrote for n IDs.
func ReadObjects(r io.Reader, n int) ([]bool, error) {
	buf := make([]byte, n+1)
	if _, err := io.ReadFull(r, buf); err != nil {
		if errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		return nil, err
	}
	if buf[n] != '\n' {
		return nil, errors.New("malformed list of objects")
	}
	exist := make([]bool, n)
	for i, b := range buf[:n] {
		if b != '0' && b != '1' {
			return nil, errors.New("malformed list of objects")
		}
		exist[i] = b == '1'
	}
	return exist, nil
}
