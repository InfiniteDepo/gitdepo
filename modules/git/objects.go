// Copyright 2027 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package git

import (
	"bufio"
	"errors"
	"io"
)

// WriteObjects writes to w, for ReadObjects, which of ids the repository has: for each in turn "1" if it names an
// object (as IsReferenceExist: a full or an abbreviated ID), "0" if not, then a newline, which tells a whole answer
// from a cut one. One git process answers for all of them: an ID the repository lacks is an answer, not a failure of
// the process.
func (repo *Repository) WriteObjects(ids []string, w io.Writer) error {
	found, err := repo.hasObjects(ids)
	if err != nil {
		return err
	}
	out := make([]byte, len(ids)+1)
	for i := range ids {
		out[i] = '0'
		if found[i] {
			out[i] = '1'
		}
	}
	out[len(ids)] = '\n'
	_, err = w.Write(out)
	return err
}

// hasObjects reports which of ids the repository has, as WriteObjects.
func (repo *Repository) hasObjects(ids []string) ([]bool, error) {
	found := make([]bool, len(ids))
	return found, repo.WithCatFileBatchCheck(repo.Ctx, func(wr io.Writer, rd *bufio.Reader) error {
		for i, id := range ids {
			if _, err := wr.Write([]byte(id + "\n")); err != nil {
				return err
			}
			found[i] = true
			if _, _, _, err := ReadBatchLine(rd); IsErrNotExist(err) {
				found[i] = false
			} else if err != nil {
				return err
			}
		}
		return nil
	})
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

// WriteLockables writes to w, for ReadLockables, what the LFS locks page shows of each of paths in the commit
// commitID: whether the commit has a file there to link to, and whether its attributes make it lockable. It is
// ErrNotExist without such a commit.
func (repo *Repository) WriteLockables(commitID string, paths []string, w io.Writer) error {
	commit, err := repo.GetCommit(commitID)
	if err != nil {
		return err
	}
	checker, err := repo.GitAttributeChecker(commit.ID.String(), "lockable")
	if err != nil {
		return err
	}
	defer checker.Close()
	out := make([]byte, len(paths)+1)
	for i, p := range paths {
		out[i] = '0'
		if entry, err := commit.GetTreeEntryByPath(p); err == nil && !entry.IsDir() {
			out[i]++
		}
		attrs, err := checker.CheckPath(p)
		if err != nil {
			return err
		}
		if attrs["lockable"].Bool().ValueOrZeroValue() {
			out[i] += 2
		}
	}
	out[len(paths)] = '\n'
	_, err = w.Write(out)
	return err
}

// ReadLockables reads what WriteLockables wrote for n paths.
func ReadLockables(r io.Reader, n int) (linkable, lockable []bool, err error) {
	buf := make([]byte, n+1)
	if _, err := io.ReadFull(r, buf); err != nil {
		if errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		return nil, nil, err
	}
	if buf[n] != '\n' {
		return nil, nil, errors.New("malformed list of lockables")
	}
	linkable, lockable = make([]bool, n), make([]bool, n)
	for i, b := range buf[:n] {
		if b < '0' || b > '3' {
			return nil, nil, errors.New("malformed list of lockables")
		}
		linkable[i], lockable[i] = (b-'0')&1 != 0, (b-'0')&2 != 0
	}
	return linkable, lockable, nil
}
