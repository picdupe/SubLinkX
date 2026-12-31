package models

import (
	"bytes"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestWriteConfigFileAtNeverPublishesPartialData(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	oldConfig := []byte("jwt_secret: old-secret\n" + string(bytes.Repeat([]byte("#"), 64*1024)))
	newConfig := []byte("jwt_secret: new-secret\n" + string(bytes.Repeat([]byte("!"), 64*1024)))
	if err := os.WriteFile(path, oldConfig, 0600); err != nil {
		t.Fatal(err)
	}

	stop := make(chan struct{})
	readErrors := make(chan string, 1)
	var readers sync.WaitGroup
	for i := 0; i < 4; i++ {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				data, err := readConfigFileAt(path)
				if err != nil {
					select {
					case readErrors <- "read failed: " + err.Error():
					default:
					}
					return
				}
				if !bytes.Equal(data, oldConfig) && !bytes.Equal(data, newConfig) {
					select {
					case readErrors <- "reader observed partial or unexpected config data":
					default:
					}
					return
				}
			}
		}()
	}

	for i := 0; i < 100; i++ {
		if err := writeConfigFileAt(path, newConfig, func(string) error { return nil }); err != nil {
			close(stop)
			readers.Wait()
			t.Fatalf("write config: %v", err)
		}
		if err := writeConfigFileAt(path, oldConfig, func(string) error { return nil }); err != nil {
			close(stop)
			readers.Wait()
			t.Fatalf("restore config: %v", err)
		}
	}
	close(stop)
	readers.Wait()
	select {
	case err := <-readErrors:
		t.Fatal(err)
	default:
	}
}
