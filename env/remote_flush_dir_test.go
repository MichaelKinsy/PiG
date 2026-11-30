package env

import (
	"context"
	"errors"
	"testing"

	durableenv "github.com/MichaelKinsy/PiG/durable/env"
)

func TestRemoteExecutionEnvFlushDir(t *testing.T) {
	remote, _ := remoteEnvironment(t)

	if err := remote.CreateDir(context.Background(), "sub", nil); err != nil {
		t.Fatal(err)
	}
	if err := remote.WriteFile(context.Background(), "a.txt", "x"); err != nil {
		t.Fatal(err)
	}

	if err := remote.FlushDir(context.Background(), "sub"); err != nil {
		t.Fatalf("FlushDir(sub) = %v, want nil", err)
	}
	var fe *durableenv.FileError
	if err := remote.FlushDir(context.Background(), "a.txt"); !errors.As(err, &fe) || fe.Code != durableenv.FileErrorNotDirectory {
		t.Fatalf("FlushDir(a.txt) = %v, want not_directory", err)
	}
	if err := remote.FlushDir(context.Background(), "missing"); !errors.As(err, &fe) || fe.Code != durableenv.FileErrorNotFound {
		t.Fatalf("FlushDir(missing) = %v, want not_found", err)
	}
}
