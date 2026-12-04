package main

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/require"
)

func TestRunPlatformsWaitsForPeerShutdown(t *testing.T) {
	for _, failed := range []string{"feishu", "telegram"} {
		t.Run(failed, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				failure := errors.New("synthetic transport stop")
				cleaning := make(chan struct{})
				allowReturn := make(chan struct{})
				run := func(name string) func(context.Context) error {
					return func(ctx context.Context) error {
						if name == failed {
							return failure
						}
						<-ctx.Done()
						close(cleaning)
						<-allowReturn
						return nil
					}
				}
				done := make(chan error, 1)
				go func() {
					done <- runPlatforms(t.Context(), run("feishu"), run("telegram"))
				}()
				<-cleaning
				synctest.Wait()
				select {
				case err := <-done:
					close(allowReturn)
					t.Error("shared runtime could close before peer cleanup completed")
					require.ErrorIs(t, err, failure)
					return
				default:
				}
				close(allowReturn)
				require.ErrorIs(t, <-done, failure)
			})
		})
	}
}
