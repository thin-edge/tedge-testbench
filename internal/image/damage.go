package image

import (
	"errors"
	"io"
	"os"
)

// Damage copies a bundle with one wrong byte in every block of 4 KiB. An update tool that reads any
// part of the content must notice it. The start and the end stay as they are, so the tool still
// accepts the signature and the description of the bundle.
func Damage(from, to string) (err error) {
	in, err := os.Open(from)
	if err != nil {
		return err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return err
	}
	out, err := os.Create(to)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, out.Close()) }()

	const block = 4096
	intact := min(info.Size()/4, 1<<20)
	buffer := make([]byte, 256*block)
	for at := int64(0); ; {
		n, err := io.ReadFull(in, buffer)
		for i := 0; i < n; i += block {
			if p := at + int64(i); p >= intact && p < info.Size()-intact {
				buffer[i] ^= 0xff
			}
		}
		if _, err := out.Write(buffer[:n]); err != nil {
			return err
		}
		at += int64(n)
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}
