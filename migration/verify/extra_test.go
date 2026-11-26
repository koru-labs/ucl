package verify

import (
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/0xPolygon/polygon-edge/consensus/ibft"
	"github.com/0xPolygon/polygon-edge/consensus/ibft/signer"
	"github.com/0xPolygon/polygon-edge/crypto"
	"github.com/0xPolygon/polygon-edge/helper/hex"
	"github.com/0xPolygon/polygon-edge/types"
	"github.com/0xPolygon/polygon-edge/validators"
	"github.com/stretchr/testify/require"
)

// network is four IBFT validators and one block, proposed by validator 0 in round 2 and not yet committed.
type network struct {
	t       *testing.T
	keys    []*ecdsa.PrivateKey
	signers []signer.Signer
	set     validators.Validators
	header  *types.Header
	hash    types.Hash
	round   uint64
}

func newNetwork(t *testing.T, size int) *network {
	t.Helper()

	nw := &network{t: t, set: validators.NewECDSAValidatorSet(), round: 2}

	for i := 0; i < size; i++ {
		key, err := crypto.GenerateECDSAPrivateKey()
		require.NoError(t, err)

		manager := signer.NewECDSAKeyManagerFromKey(key)
		nw.keys = append(nw.keys, key)
		nw.signers = append(nw.signers, signer.NewSigner(manager, manager))
		require.NoError(t, nw.set.Add(validators.NewECDSAValidator(crypto.PubKeyToAddress(&key.PublicKey))))
	}

	header := &types.Header{Number: 1, GasLimit: 30_000_000, Timestamp: 1_700_000_000, Difficulty: 1}
	nw.signers[0].InitIBFTExtra(header, nw.set, nil)

	header, err := nw.signers[0].WriteProposerSeal(header)
	require.NoError(t, err)

	nw.hash, err = nw.signers[0].CalculateHeaderHash(header)
	require.NoError(t, err)

	nw.header = header

	return nw
}

// committed is the block's extraData with the committed seals of the validators named, each signing what, by default
// the block's proposal hash.
func (nw *network) committed(sealers []int, what *types.Hash) string {
	nw.t.Helper()

	sealed := ibft.ProposalHash(nw.hash, &nw.round)
	if what != nil {
		sealed = *what
	}

	seals := map[types.Address][]byte{}

	for _, i := range sealers {
		seal, err := nw.signers[i].CreateCommittedSeal(sealed.Bytes())
		require.NoError(nw.t, err)

		seals[nw.signers[i].Address()] = seal
	}

	header, err := nw.signers[0].WriteCommittedSeals(nw.header.Copy(), nw.round, seals)
	require.NoError(nw.t, err)

	return hex.EncodeToHex(header.ExtraData)
}

func newVerifierForExtra(t *testing.T) *verifier {
	t.Helper()

	s, err := newHashSigner()
	require.NoError(t, err)

	return &verifier{cfg: Config{MaxFailures: 100}, signer: s, report: &Report{}}
}

// The same block as two ucl nodes hold it, each with the committed seals of another quorum: ucl's hash leaves them
// out, so pitau's copy, taken from one node, differs from another node's in those bytes alone. That is no failure.
// It used to be one: extraData was compared byte for byte, so the verifier failed on most blocks when it asked
// another ucl node than the one the export came from, as through a load balancer.
func TestExtraDataWithAnotherQuorumOfSealsIsTheSameBlock(t *testing.T) {
	nw := newNetwork(t, 4)
	v := newVerifierForExtra(t)

	pitau, ucl := nw.committed([]int{0, 1, 2}, nil), nw.committed([]int{1, 2, 3}, nil)
	require.NotEqual(t, pitau, ucl)

	v.extraData(1, nw.hash.String(), pitau, ucl)

	require.Empty(t, v.report.Failures)
}

// pitau's copy must still carry a quorum of valid seals over ucl's hash.
func TestExtraDataNeedsAQuorumOfValidSealsOnPitau(t *testing.T) {
	nw := newNetwork(t, 4)
	ucl := nw.committed([]int{1, 2, 3}, nil)

	t.Run("too few seals", func(t *testing.T) {
		v := newVerifierForExtra(t)
		v.extraData(1, nw.hash.String(), nw.committed([]int{0, 1}, nil), ucl)

		require.Len(t, v.report.Failures, 1)
		require.Contains(t, v.report.Failures[0].Detail, "not those of 3 of the block's 4 validators")
	})

	t.Run("seals over another hash", func(t *testing.T) {
		v := newVerifierForExtra(t)
		other := types.StringToHash("0x01")
		v.extraData(1, nw.hash.String(), nw.committed([]int{0, 1, 2}, &other), ucl)

		require.Len(t, v.report.Failures, 1)
		require.Contains(t, v.report.Failures[0].Detail, "committed seals")
	})
}

// Anything but the committed seals that differs is a failure: here another validator set in pitau's copy.
func TestExtraDataBeyondTheSealsMustBeTheSame(t *testing.T) {
	nw := newNetwork(t, 4)
	other := newNetwork(t, 4)
	v := newVerifierForExtra(t)

	v.extraData(1, nw.hash.String(), other.committed([]int{0, 1, 2}, nil), nw.committed([]int{0, 1, 2}, nil))

	require.Len(t, v.report.Failures, 1)
	require.Contains(t, v.report.Failures[0].Detail, "beyond the committed seals")
}

// blockNode answers eth_getBlockByNumber with one header, as a JSON-RPC node does.
func blockNode(t *testing.T, header map[string]interface{}) *client {
	t.Helper()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID json.RawMessage `json:"id"`
		}

		_ = json.NewDecoder(r.Body).Decode(&req)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"jsonrpc": "2.0", "id": req.ID, "result": header})
	}))
	t.Cleanup(srv.Close)

	return newClient(srv.URL)
}

// Through the header comparison: the block of TestExtraDataWithAnotherQuorumOfSealsIsTheSameBlock, as pitau and as
// another ucl node answer it, passes; the same answers with a quorum too small on pitau fail.
func TestHeaderFieldsCompareExtraDataWithoutTheCommittedSeals(t *testing.T) {
	nw := newNetwork(t, 4)
	header := func(extra string) map[string]interface{} {
		return map[string]interface{}{"hash": nw.hash.String(), "number": "0x1", "baseFeePerGas": "0x0", "extraData": extra}
	}
	ucl := blockNode(t, header(nw.committed([]int{1, 2, 3}, nil)))

	v := newVerifierForExtra(t)
	v.pitau, v.ucl = blockNode(t, header(nw.committed([]int{0, 1, 2}, nil))), ucl
	require.NoError(t, v.headerFields(context.Background(), 1))
	require.Empty(t, v.report.Failures)

	v = newVerifierForExtra(t)
	v.pitau, v.ucl = blockNode(t, header(nw.committed([]int{0, 1}, nil))), ucl
	require.NoError(t, v.headerFields(context.Background(), 1))
	require.Len(t, v.report.Failures, 1)
}
