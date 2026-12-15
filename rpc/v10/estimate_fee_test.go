package rpcv10_test

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/NethermindEth/juno/blockchain/networks"
	"github.com/NethermindEth/juno/core"
	"github.com/NethermindEth/juno/core/felt"
	"github.com/NethermindEth/juno/mocks"
	"github.com/NethermindEth/juno/rpc/devnet"
	rpcv10 "github.com/NethermindEth/juno/rpc/v10"
	"github.com/NethermindEth/juno/starknet"
	"github.com/NethermindEth/juno/utils/log"
	"github.com/NethermindEth/juno/vm"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

const rpcVersion = devnet.Version0_10

func estimateFeeParams(blockID, flags string, transactions ...devnet.Transaction) string {
	request := make([]string, len(transactions))
	for i := range transactions {
		request[i] = transactions[i].String()
	}
	return fmt.Sprintf(`{"request":[%s],"simulation_flags":%s,"block_id":%s}`,
		strings.Join(request, ","), flags, blockID)
}

// estimateFee returns the estimates of the transactions. The call must succeed.
func estimateFee(
	t *testing.T, node *devnet.Node, blockID, flags string, transactions ...devnet.Transaction,
) []devnet.FeeEstimate {
	t.Helper()
	params := estimateFeeParams(blockID, flags, transactions...)
	var estimates []devnet.FeeEstimate
	node.MustCall(t, "starknet_estimateFee", params, &estimates)
	require.Len(t, estimates, len(transactions))
	return estimates
}

func TestEstimateFee(t *testing.T) {
	t.Parallel()
	recipient := felt.FromUint64[felt.Address](0x105)

	t.Run("the estimates equal the fees of the mined transactions", func(t *testing.T) {
		t.Parallel()
		node := devnet.New(t, rpcVersion)
		sender := node.Account(t, "0x101")
		transactions := []devnet.Transaction{
			sender.InvokeV3(t, 0, devnet.TransferSTRK(&recipient, 1000)),
			sender.InvokeV3(t, 1, devnet.TransferSTRK(&recipient, 2000)),
		}

		params := estimateFeeParams(`"latest"`, `[]`, transactions...)
		response := node.Call(t, "starknet_estimateFee", params)
		require.Empty(t, response.Error)
		steps, err := strconv.Atoi(response.Header.Get("X-Cairo-Steps"))
		require.NoError(t, err)
		assert.Positive(t, steps)
		var estimates []devnet.FeeEstimate
		require.NoError(t, json.Unmarshal(response.Result, &estimates))
		require.Len(t, estimates, len(transactions))

		// Block 1 is the latest block and the pre_confirmed block is empty, so these block IDs
		// give the same state as "latest".
		for _, blockID := range []string{
			`"pre_confirmed"`,
			`{"block_number":1}`,
			fmt.Sprintf(`{"block_hash":%q}`, node.BlockHash(t, 1)),
		} {
			got := estimateFee(t, node.Node, blockID, `[]`, transactions...)
			assert.Equal(t, estimates, got, blockID)
		}

		node.Submit(t, transactions...)
		node.MakeBlock(t)
		for i, transaction := range transactions {
			assert.Equal(t, node.ActualFee(t, &transaction.Hash), estimates[i].OverallFee)
			assert.Equal(t, estimates[i].GasCost(), estimates[i].OverallFee)
			assert.Equal(t, "FRI", estimates[i].Unit)
		}
	})

	// The VM searches the L2 gas of a deploy account and adds 10 % to the gas that it finds.
	t.Run("the estimate of a deploy account is at most 10 % above its fee", func(t *testing.T) {
		t.Parallel()
		node := devnet.New(t, rpcVersion)
		account := node.NewAccount(t)
		funder := node.Account(t, "0x101")
		node.Submit(t, funder.InvokeV3(t, 0, devnet.TransferSTRK(&account.Address, 1e15)))
		node.MakeBlock(t)

		deploy := account.DeployAccountV3(t)
		estimate := estimateFee(t, node.Node, `"latest"`, `[]`, deploy)[0].OverallFee
		node.Submit(t, deploy)
		node.MakeBlock(t)
		fee := node.ActualFee(t, &deploy.Hash)

		assert.GreaterOrEqual(t, estimate.Cmp(&fee), 0)
		// 10 × (estimate − fee) ≤ fee
		ten := felt.FromUint64[felt.Felt](10)
		var margin felt.Felt
		margin.Sub(&estimate, &fee).Mul(&margin, &ten)
		assert.LessOrEqual(t, margin.Cmp(&fee), 0)
	})

	// The subtests below make no block, so they share one devnet.
	node := devnet.New(t, rpcVersion)
	sender := node.Account(t, "0x101")
	transfer := sender.InvokeV3(t, 0, devnet.TransferSTRK(&recipient, 1000))

	t.Run("SKIP_VALIDATE estimates a transaction with a wrong signature", func(t *testing.T) {
		t.Parallel()
		invalid := transfer.With("signature", []string{"0x1", "0x2"})

		params := estimateFeeParams(`"latest"`, `[]`, invalid)
		response := node.Call(t, "starknet_estimateFee", params)
		devnet.RequireExecutionError(t, response.Error, 0, "Account: invalid signature")
		assert.Equal(t, "0", response.Header.Get("X-Cairo-Steps"))

		validated := estimateFee(t, node.Node, `"latest"`, `[]`, transfer)
		unvalidated := estimateFee(t, node.Node, `"latest"`, `["SKIP_VALIDATE"]`, invalid)
		assert.Negative(t, unvalidated[0].OverallFee.Cmp(&validated[0].OverallFee))
	})

	t.Run("a block with no L2 and no L1 data gas price uses the price 1", func(t *testing.T) {
		t.Parallel()
		// The genesis block has an L1 gas price of 0 and no other gas prices.
		estimate := estimateFee(t, node.Node, `{"block_number":0}`, `[]`, transfer)[0]
		one := felt.FromUint64[felt.Felt](1)
		assert.True(t, estimate.L1GasPrice.IsZero())
		assert.Equal(t, one, estimate.L2GasPrice)
		assert.Equal(t, one, estimate.L1DataGasPrice)
		// The VM charges the price 1 for the L1 gas price 0, so overall_fee is not the sum of the
		// gas costs.
		assert.False(t, estimate.OverallFee.IsZero())
	})

	t.Run("an estimate does not need a fee token balance", func(t *testing.T) {
		t.Parallel()
		noSTRK := node.Account(t, "0x102")
		balance := node.STRKBalance(t, `"latest"`, &noSTRK.Address)
		require.True(t, balance.IsZero())
		view := devnet.Invocation{
			To:       devnet.STRKAddress,
			Selector: devnet.Selector("balanceOf"),
			Calldata: []felt.Felt{felt.Felt(noSTRK.Address)},
		}
		estimateFee(t, node.Node, `"latest"`, `[]`, noSTRK.InvokeV3(t, 0, view))
	})

	t.Run("errors", func(t *testing.T) {
		t.Parallel()
		noSuchFunction := sender.InvokeV3(t, 1, devnet.Invocation{
			To:       devnet.STRKAddress,
			Selector: devnet.Selector("no_such_function"),
		})
		blockNotFound := `{"code":24,"message":"Block not found"}`

		tests := []struct {
			name   string
			params string
			check  func(t *testing.T, rpcErr json.RawMessage)
		}{
			{
				name:   "missing block number",
				params: estimateFeeParams(`{"block_number":99}`, `[]`, transfer),
				check: func(t *testing.T, rpcErr json.RawMessage) {
					require.JSONEq(t, blockNotFound, string(rpcErr))
				},
			},
			{
				name:   "missing block hash",
				params: estimateFeeParams(`{"block_hash":"0x123"}`, `[]`, transfer),
				check: func(t *testing.T, rpcErr json.RawMessage) {
					require.JSONEq(t, blockNotFound, string(rpcErr))
				},
			},
			{
				name:   "the second transaction fails",
				params: estimateFeeParams(`"latest"`, `[]`, transfer, noSuchFunction),
				check: func(t *testing.T, rpcErr json.RawMessage) {
					devnet.RequireExecutionError(t, rpcErr, 1, "Result::unwrap failed")
				},
			},
			{
				name:   "simulation flag that estimateFee does not accept",
				params: estimateFeeParams(`"latest"`, `["SKIP_FEE_CHARGE"]`, transfer),
				check: func(t *testing.T, rpcErr json.RawMessage) {
					devnet.RequireInvalidParams(t, rpcErr, "SKIP_FEE_CHARGE")
				},
			},
			{
				name:   "no sender address",
				params: estimateFeeParams(`"latest"`, `[]`, transfer.Without("sender_address")),
				check: func(t *testing.T, rpcErr json.RawMessage) {
					devnet.RequireInvalidParams(t, rpcErr, "SenderAddress")
				},
			},
			{
				name:   "no resource bounds",
				params: estimateFeeParams(`"latest"`, `[]`, transfer.Without("resource_bounds")),
				check: func(t *testing.T, rpcErr json.RawMessage) {
					devnet.RequireInvalidParams(t, rpcErr, "ResourceBounds")
				},
			},
		}
		for _, test := range tests {
			t.Run(test.name, func(t *testing.T) {
				response := node.Call(t, "starknet_estimateFee", test.params)
				require.Empty(t, response.Result)
				test.check(t, response.Error)
			})
		}
	})
}

func TestEstimateFeePreConfirmed(t *testing.T) {
	t.Parallel()
	node, next := devnet.NewPendingInvokeFixture(t, rpcVersion)

	response := node.Call(t, "starknet_estimateFee", estimateFeeParams(`"latest"`, `[]`, next))
	require.Empty(t, response.Result)
	devnet.RequireExecutionError(t, response.Error, 0, "nonce")

	fees := estimateFee(t, node.Node, `"pre_confirmed"`, `[]`, next)
	assert.Equal(t, "FRI", fees[0].Unit)
	assert.False(t, fees[0].OverallFee.IsZero())
}

func TestEstimateMessageFee(t *testing.T) {
	t.Parallel()
	node := devnet.New(t, rpcVersion)
	// The deposit handler accepts messages from this L1 address only.
	const l1Sender = "0x8359e4b0152ed5a731162d3c7b0d8d56edb165a0"
	message := func(from, to, function string) string {
		selector := devnet.Selector(function)
		return fmt.Sprintf(
			`{"from_address":%q,"to_address":%q,"entry_point_selector":%q,"payload":["0x105","0x10"]}`,
			from, to, selector.String(),
		)
	}
	deposit := message(l1Sender, devnet.L1HandlerAddress.String(), "deposit")
	// 5e13 wei, the lowest fee that the L1 core contract accepts for a message.
	minFee := felt.FromUint64[felt.Felt](50_000_000_000_000)

	t.Run("the overall fee is at least the minimum fee", func(t *testing.T) {
		t.Parallel()
		for _, blockID := range []string{`"latest"`, `"pre_confirmed"`, `{"block_number":1}`} {
			t.Run(blockID, func(t *testing.T) {
				params := fmt.Sprintf(`{"message":%s,"block_id":%s}`, deposit, blockID)
				var estimate devnet.FeeEstimate
				node.MustCall(t, "starknet_estimateMessageFee", params, &estimate)
				assert.Equal(t, "WEI", estimate.Unit)
				gasCost := estimate.GasCost()
				require.Negative(t, gasCost.Cmp(&minFee), "the devnet gas prices are 1")
				assert.Equal(t, minFee, estimate.OverallFee)
			})
		}
	})

	t.Run("errors", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name    string
			params  string
			wantErr string
		}{
			{
				name:    "missing block",
				params:  fmt.Sprintf(`{"message":%s,"block_id":{"block_number":99}}`, deposit),
				wantErr: `{"code":24,"message":"Block not found"}`,
			},
			{
				name: "L1 address that is not 20 bytes",
				params: fmt.Sprintf(`{"message":%s,"block_id":"latest"}`,
					message("0x1", devnet.L1HandlerAddress.String(), "deposit")),
				wantErr: `{"code":-32602,"message":"Invalid Params","data":"invalid length 1, want 40"}`,
			},
			{
				name: "unknown contract",
				params: fmt.Sprintf(`{"message":%s,"block_id":"latest"}`,
					message(l1Sender, "0xdead", "deposit")),
				wantErr: `{"code":20,"message":"Contract not found"}`,
			},
		}
		for _, test := range tests {
			t.Run(test.name, func(t *testing.T) {
				response := node.Call(t, "starknet_estimateMessageFee", test.params)
				require.JSONEq(t, test.wantErr, string(response.Error))
			})
		}
	})

	t.Run("the handler fails", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name    string
			message string
			reason  string
		}{
			{
				name: "message from another L1 address",
				message: message("0x0000000000000000000000000000000000000001",
					devnet.L1HandlerAddress.String(), "deposit"),
				reason: "An ASSERT_EQ instruction failed",
			},
			{
				name:    "no such L1 handler",
				message: message(l1Sender, devnet.L1HandlerAddress.String(), "no_such_handler"),
				reason:  "ENTRYPOINT_NOT_FOUND",
			},
		}
		for _, test := range tests {
			t.Run(test.name, func(t *testing.T) {
				params := fmt.Sprintf(`{"message":%s,"block_id":"latest"}`, test.message)
				response := node.Call(t, "starknet_estimateMessageFee", params)
				var got struct {
					Code    int    `json:"code"`
					Message string `json:"message"`
					Data    struct {
						RevertError json.RawMessage `json:"revert_error"`
					} `json:"data"`
				}
				require.NoError(t, json.Unmarshal(response.Error, &got), string(response.Error))
				assert.Equal(t, 40, got.Code)
				assert.Equal(t, "Contract error", got.Message)
				assert.Contains(t, string(got.Data.RevertError), test.reason)
			})
		}
	})
}

func TestEstimateMessageFeePreConfirmed(t *testing.T) {
	t.Parallel()
	dev := devnet.New(t, rpcVersion)
	address := felt.NewFromUint64[felt.Address](0xabc)
	diff := &starknet.StateDiff{}
	diff.DeployedContracts = append(diff.DeployedContracts, struct {
		Address   *felt.Address   `json:"address"`
		ClassHash *felt.ClassHash `json:"class_hash"`
	}{address, &devnet.L1HandlerClassHash})
	source := &devnet.PreConfirmedSource{
		Number: 2,
		Latest: devnet.FixturePreConfirmedBlock("deployment", devnet.FixtureInvoke(100), diff),
	}
	node := dev.NodeWithPreConfirmedSource(t, rpcVersion, source)
	node.PollPreConfirmed(t)

	selector := devnet.Selector("deposit")
	fields := map[string]any{
		"block_id": "latest",
		"message": map[string]any{
			"from_address": "0x8359e4b0152ed5a731162d3c7b0d8d56edb165a0",
			"to_address":   address.String(), "entry_point_selector": selector.String(),
			"payload": []string{"0x105", "0x10"},
		},
	}
	response := node.Call(t, "starknet_estimateMessageFee", devnet.JSONParams(t, fields))
	require.Empty(t, response.Result)
	assert.JSONEq(t, `{"code":20,"message":"Contract not found"}`, string(response.Error))
	fields["block_id"] = "pre_confirmed"
	var fee devnet.FeeEstimate
	node.MustCall(t, "starknet_estimateMessageFee", devnet.JSONParams(t, fields), &fee)
	assert.Equal(t, "WEI", fee.Unit)
	assert.False(t, fee.OverallFee.IsZero())
}

func TestEstimateMessageFeeAboveMinimumIsUnchanged(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	mockReader := mocks.NewMockReader(mockCtrl)
	mockReader.EXPECT().Network().Return(&networks.Mainnet).AnyTimes()
	mockVM := mocks.NewMockVM(mockCtrl)
	handler := rpcv10.New(mockReader, mocks.NewMockSyncReader(mockCtrl), mockVM, log.NewNopZapLogger())

	msg := &rpcv10.MsgFromL1{
		To:       felt.FromUint64[felt.Address](0xABCD),
		Selector: felt.FromUint64[felt.Felt](0x1),
		Payload:  []felt.Felt{felt.FromUint64[felt.Felt](0xCAFE)},
	}
	mockState := mocks.NewMockStateReader(mockCtrl)
	mockReader.EXPECT().HeadState().Return(mockState, nopCloser, nil)
	mockReader.EXPECT().HeadsHeader().Return(&core.Header{}, nil)
	mockState.EXPECT().ContractClassHash(&msg.To).Return(felt.ClassHash{}, nil)

	want := felt.FromUint64[felt.Felt](60_000_000_000_000)
	mockVM.EXPECT().EstimateFee(gomock.Any(), nil, gomock.Any(), mockState, gomock.Any()).
		Return(vm.ExecutionResults{
			OverallFees:      []*felt.Felt{&want},
			DataAvailability: []core.DataAvailability{{}},
			GasConsumed:      []core.GasConsumed{{}},
			Traces:           []vm.TransactionTrace{{Type: vm.TxnL1Handler}},
		}, nil)

	blockID := rpcv10.BlockIDLatest()
	got, _, err := handler.EstimateMessageFee(t.Context(), msg, &blockID)
	require.Nil(t, err)
	assert.Equal(t, want, *got.OverallFee)
}
