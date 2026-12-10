package server

import (
	"context"
	"fmt"
	"testing"

	"github.com/CatalystCommunity/corndogs/corndogs/server/clustering"
	"github.com/CatalystCommunity/corndogs/corndogs/server/csilrpc"
	"github.com/stretchr/testify/require"
)

func TestClusterFailureStatus(t *testing.T) {
	for _, tc := range []struct {
		err    error
		status csilrpc.Status
	}{
		{fmt.Errorf("%w leader=node:5080", clustering.ErrNotLeader), csilrpc.StatusUnavailable},
		{clustering.ErrNoQuorum, csilrpc.StatusUnavailable},
		{clustering.ErrCommitTimeout, csilrpc.StatusInternal},
	} {
		route := func(context.Context, []byte) (string, []byte, error) { return "", nil, tc.err }
		result := dispatchRPC(context.Background(), map[string]rpcHandlerFunc{"SubmitTask": route},
			&csilrpc.RpcRequest{Service: rpcServiceName, Op: "SubmitTask"})
		require.Equal(t, tc.status, result.Status)
		require.Equal(t, tc.err.Error(), result.Message)
	}
}
