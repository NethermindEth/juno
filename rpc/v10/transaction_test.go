package rpcv10_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/NethermindEth/juno/adapters/adaptfeeder/adaptfeedertest"
	"github.com/NethermindEth/juno/adapters/sn2core"
	"github.com/NethermindEth/juno/blockchain"
	"github.com/NethermindEth/juno/blockchain/networks"
	"github.com/NethermindEth/juno/broadcaster"
	broadcastertestutils "github.com/NethermindEth/juno/broadcaster/testutils"
	"github.com/NethermindEth/juno/clients/feeder"
	"github.com/NethermindEth/juno/clients/gateway"
	"github.com/NethermindEth/juno/core"
	"github.com/NethermindEth/juno/core/felt"
	"github.com/NethermindEth/juno/core/indexed"
	"github.com/NethermindEth/juno/core/pending"
	"github.com/NethermindEth/juno/db"
	"github.com/NethermindEth/juno/jsonrpc"
	"github.com/NethermindEth/juno/mocks"
	"github.com/NethermindEth/juno/pruner"
	"github.com/NethermindEth/juno/pruner/testutils"
	"github.com/NethermindEth/juno/rpc/rpccore"
	rpc "github.com/NethermindEth/juno/rpc/v10"
	"github.com/NethermindEth/juno/starknet"
	"github.com/NethermindEth/juno/sync/preconfirmed"
	"github.com/NethermindEth/juno/utils/compression"
	"github.com/NethermindEth/juno/utils/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

var validate = rpc.Validator()

func TestTransactionByHashNotFound(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	t.Cleanup(mockCtrl.Finish)
	mockReader := mocks.NewMockReader(mockCtrl)
	mockSyncReader := mocks.NewMockSyncReader(mockCtrl)

	txHash := felt.NewRandom[felt.TransactionHash]()

	// The finalised store is read again after the pre_confirmed miss.
	mockReader.EXPECT().TransactionByHash(txHash).Return(nil, db.ErrKeyNotFound).Times(2)
	mockSyncReader.EXPECT().ReadPreConfirmedChain().
		Return(preconfirmed.ChainReader{}, db.ErrKeyNotFound)
	mockSyncReader.EXPECT().RequestPreConfirmedChain().
		Return(preconfirmed.ChainReader{}, db.ErrKeyNotFound)

	handler := rpc.New(mockReader, mockSyncReader, nil, nil)

	tx, rpcErr := handler.TransactionByHash(txHash, rpc.ResponseFlags{})
	assert.Empty(t, tx)
	assert.Equal(t, rpccore.ErrTxnHashNotFound, rpcErr)
}

func TestTransactionByHashNotFoundInPreConfirmedBlock(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	t.Cleanup(mockCtrl.Finish)
	mockReader := mocks.NewMockReader(mockCtrl)
	mockSyncReader := mocks.NewMockSyncReader(mockCtrl)

	searchTxHash := felt.NewFromUint64[felt.TransactionHash](0x123456)

	otherTxHash := felt.NewFromUint64[felt.TransactionHash](0x789abc)
	preConfirmedTx := &core.InvokeTransaction{
		TransactionHash: otherTxHash,
		Version:         felt.NewFromUint64[felt.TransactionVersion](1),
	}

	preConfirmed := pending.PreConfirmed{
		Block: &core.Block{
			Transactions: []core.Transaction{preConfirmedTx},
		},
	}
	mockReader.EXPECT().TransactionByHash(searchTxHash).Return(nil, db.ErrKeyNotFound).Times(2)
	mockSyncReader.EXPECT().ReadPreConfirmedChain().Return(mustNewChain(t, &preConfirmed), nil)
	mockSyncReader.EXPECT().RequestPreConfirmedChain().Return(mustNewChain(t, &preConfirmed), nil)

	handler := rpc.New(mockReader, mockSyncReader, nil, nil)

	tx, rpcErr := handler.TransactionByHash(searchTxHash, rpc.ResponseFlags{})
	assert.Empty(t, tx)
	assert.Equal(t, rpccore.ErrTxnHashNotFound, rpcErr)
}

func TestTransactionByHash(t *testing.T) {
	tests := map[string]struct {
		hash           string
		network        *networks.Network
		block          uint64
		index          int
		expected       string
		responseFlags  rpc.ResponseFlags
		withProofFacts bool
	}{
		"DECLARE v1": {
			hash:    "0x1b4d9f09276629d496af1af8ff00173c11ff146affacb1b5c858d7aa89001ae",
			network: &networks.Mainnet,
			block:   16697,
			index:   22,
			expected: `{
			"type": "DECLARE",
			"transaction_hash": "0x1b4d9f09276629d496af1af8ff00173c11ff146affacb1b5c858d7aa89001ae",
			"max_fee": "0xf6dbd653833",
			"version": "0x1",
			"signature": [
		"0x221b9576c4f7b46d900a331d89146dbb95a7b03d2eb86b4cdcf11331e4df7f2",
		"0x667d8062f3574ba9b4965871eec1444f80dacfa7114e1d9c74662f5672c0620"
		],
		"nonce": "0x5",
		"class_hash": "0x7aed6898458c4ed1d720d43e342381b25668ec7c3e8837f761051bf4d655e54",
		"sender_address": "0x39291faa79897de1fd6fb1a531d144daa1590d058358171b83eadb3ceafed8"
		}`,
		},

		"DECLARE v0": {
			hash:    "0x222f8902d1eeea76fa2642a90e2411bfd71cffb299b3a299029e1937fab3fe4",
			network: &networks.Mainnet,
			block:   2889,
			index:   46,
			expected: `{
				"transaction_hash": "0x222f8902d1eeea76fa2642a90e2411bfd71cffb299b3a299029e1937fab3fe4",
				"type": "DECLARE",
				"max_fee": "0x0",
				"version": "0x0",
				"signature": [],
				"class_hash": "0x2760f25d5a4fb2bdde5f561fd0b44a3dee78c28903577d37d669939d97036a0",
				"sender_address": "0x1"
			}`,
		},

		"L1 Handler v0 with nonce": {
			hash:    "0x537eacfd3c49166eec905daff61ff7feef9c133a049ea2135cb94eec840a4a8",
			network: &networks.Mainnet,
			block:   1059,
			index:   14,
			expected: `{
       "type": "L1_HANDLER",
       "transaction_hash": "0x537eacfd3c49166eec905daff61ff7feef9c133a049ea2135cb94eec840a4a8",
       "version": "0x0",
       "nonce": "0x2",
       "contract_address": "0xda8054260ec00606197a4103eb2ef08d6c8af0b6a808b610152d1ce498f8c3",
       "entry_point_selector": "0xc73f681176fc7b3f9693986fd7b14581e8d540519e27400e88b8713932be01",
       "calldata": [
           "0x142273bcbfca76512b2a05aed21f134c4495208",
           "0x160c35f9f962e1bc997f9133d9fb231afd5799f7d63dcbcd506af4866b3874",
           "0x16345785d8a0000",
           "0x0",
           "0x3"
       ]
   }`,
		},
		"L1 Handler v0 without nonce": {
			hash:    "0x5d50b7020f7cf8033fd7d913e489f47edf74fbf3c8ada85be512c7baa6a2eab",
			network: &networks.Mainnet,
			block:   192,
			index:   22,
			expected: `{
				"type": "L1_HANDLER",
				"transaction_hash":  "0x5d50b7020f7cf8033fd7d913e489f47edf74fbf3c8ada85be512c7baa6a2eab",
				"version": "0x0",
				"nonce": "0x0",
				"contract_address":  "0x58b43819bb12aba8ab3fb2e997523e507399a3f48a1e2aa20a5fb7734a0449f",
				"entry_point_selector": "0xe3f5e9e1456ffa52a3fbc7e8c296631d4cc2120c0be1e2829301c0d8fa026b",
				"calldata": [
					"0x5474c49483aa09993090979ade8101ebb4cdce4a",
					"0xabf8dd8438d1c21e83a8b5e9c1f9b58aaf3ed360",
					"0x2",
					"0x4c04fac82913f01a8f01f6e15ff7e834ff2d9a9a1d8e9adffc7bd45692f4f9a"
				]
			}`,
		},

		"Invoke v1": {
			hash:    "0x2897e3cec3e24e4d341df26b8cf1ab84ea1c01a051021836b36c6639145b497",
			network: &networks.Mainnet,
			block:   16730,
			index:   251,
			expected: `{
       "type": "INVOKE",
       "transaction_hash": "0x2897e3cec3e24e4d341df26b8cf1ab84ea1c01a051021836b36c6639145b497",
       "max_fee": "0x17f0de82f4be6",
       "version": "0x1",
       "signature": [
           "0x383ba105b6d0f59fab96a412ad267213ddcd899e046278bdba64cd583d680b",
           "0x1896619a17fde468978b8d885ffd6f5c8f4ac1b188233b81b91bcf7dbc56fbd"
       ],
       "nonce": "0x42",
       "sender_address": "0x1fc039de7d864580b57a575e8e6b7114f4d2a954d7d29f876b2eb3dd09394a0",
       "calldata": [
           "0x1",
           "0x727a63f78ee3f1bd18f78009067411ab369c31dece1ae22e16f567906409905",
           "0x22de356837ac200bca613c78bd1fcc962a97770c06625f0c8b3edeb6ae4aa59",
           "0x0",
           "0xb",
           "0xb",
           "0xa",
           "0x6db793d93ce48bc75a5ab02e6a82aad67f01ce52b7b903090725dbc4000eaa2",
           "0x6141eac4031dfb422080ed567fe008fb337b9be2561f479a377aa1de1d1b676",
           "0x27eb1a21fa7593dd12e988c9dd32917a0dea7d77db7e89a809464c09cf951c0",
           "0x400a29400a34d8f69425e1f4335e6a6c24ce1111db3954e4befe4f90ca18eb7",
           "0x599e56821170a12cdcf88fb8714057ce364a8728f738853da61d5b3af08a390",
           "0x46ad66f467df625f3b2dd9d3272e61713e8f74b68adac6718f7497d742cfb17",
           "0x4f348b585e6c1919d524a4bfe6f97230ecb61736fe57534ec42b628f7020849",
           "0x19ae40a095ffe79b0c9fc03df2de0d2ab20f59a2692ed98a8c1062dbf691572",
           "0xe120336994adef6c6e47694f87278686511d4622997d4a6f216bd6e9fa9acc",
           "0x56e6637a4958d062db8c8198e315772819f64d915e5c7a8d58a99fa90ff0742"
       ]
   }`,
		},

		"DEPLOY v0": {
			hash:    "0x6486c6303dba2f364c684a2e9609211c5b8e417e767f37b527cda51e776e6f0",
			network: &networks.Mainnet,
			block:   16259,
			index:   245,
			expected: `{
       "type": "DEPLOY",
       "transaction_hash": "0x6486c6303dba2f364c684a2e9609211c5b8e417e767f37b527cda51e776e6f0",
       "version": "0x0",
       "class_hash": "0x46f844ea1a3b3668f81d38b5c1bd55e816e0373802aefe732138628f0133486",
       "contract_address_salt": "0x74dc2fe193daf1abd8241b63329c1123214842b96ad7fd003d25512598a956b",
       "constructor_calldata": [
           "0x6d706cfbac9b8262d601c38251c5fbe0497c3a96cc91a92b08d91b61d9e70c4",
           "0x79dc0da7c54b95f10aa182ad0a46400db63156920adb65eca2654c0945a463",
           "0x2",
           "0x6658165b4984816ab189568637bedec5aa0a18305909c7f5726e4a16e3afef6",
           "0x6b648b36b074a91eee55730f5f5e075ec19c0a8f9ffb0903cefeee93b6ff328"
       ]
   }`,
		},

		"DEPLOY ACCOUNT v1": {
			hash:    "0xd61fc89f4d1dc4dc90a014957d655d38abffd47ecea8e3fa762e3160f155f2",
			network: &networks.Mainnet,
			block:   7320,
			index:   31,
			expected: `{
       "type": "DEPLOY_ACCOUNT",
       "transaction_hash": "0xd61fc89f4d1dc4dc90a014957d655d38abffd47ecea8e3fa762e3160f155f2",
       "max_fee": "0xb5e620f48000",
       "version": "0x1",
       "signature": [
           "0x41c3543008dd65ed98c767e5d218b0c0ce1bd0cd60877824951a6f87cc1637d",
           "0x7f803845aa7e43d183fd05cd553c64711b1c49af69a155fe8144e8da9a5a50d"
       ],
       "nonce": "0x0",
       "class_hash": "0x1fac3074c9d5282f0acc5c69a4781a1c711efea5e73c550c5d9fb253cf7fd3d",
       "contract_address_salt": "0x14e2ae44cbb50dff0e18140e7c415c1f281207d06fd6a0106caf3ff21e130d8",
       "constructor_calldata": [
           "0x6113c1775f3d0fda0b45efbb69f6e2306da3c174df523ef0acdd372bf0a61cb"
       ]
   }`,
		},

		"INVOKE v0": {
			hash:    "0xf1d99fb97509e0dfc425ddc2a8c5398b74231658ca58b6f8da92f39cb739e",
			network: &networks.Mainnet,
			block:   8,
			index:   12,
			expected: `{
       "type": "INVOKE",
       "transaction_hash": "0xf1d99fb97509e0dfc425ddc2a8c5398b74231658ca58b6f8da92f39cb739e",
       "max_fee": "0x0",
       "version": "0x0",
       "signature": [],
       "contract_address": "0x43324c97e376d7d164abded1af1e73e9ce8214249f711edb7059c1ca34560e8",
       "entry_point_selector": "0x317eb442b72a9fae758d4fb26830ed0d9f31c8e7da4dbff4e8c59ea6a158e7f",
       "calldata": [
           "0x1b654cb59f978da2eee76635158e5ff1399bf607cb2d05e3e3b4e41d7660ca2",
           "0x2",
           "0x5f743efdb29609bfc2002041bdd5c72257c0c6b5c268fc929a3e516c171c731",
           "0x635afb0ea6c4cdddf93f42287b45b67acee4f08c6f6c53589e004e118491546"
       ]
   }`,
		},
		"DECLARE v3": {
			hash:    "0x30c852c522274765e1d681bc8a84ce7c41118370ef2ba7d18a427ed29f5b155",
			network: &networks.Sepolia,
			block:   570000,
			index:   6,
			expected: `{
		"transaction_hash": "0x30c852c522274765e1d681bc8a84ce7c41118370ef2ba7d18a427ed29f5b155",
		"type": "DECLARE",
		"version": "0x3",
		"nonce": "0x2b",
		"sender_address": "0x36d67ab362562a97f9fba8a1051cf8e37ff1a1449530fb9f1f0e32ac2da7d06",
		"class_hash": "0x224518978adb773cfd4862a894e9d333192fbd24bc83841dc7d4167c09b89c5",
		"compiled_class_hash": "0x6ff9f7df06da94198ee535f41b214dce0b8bafbdb45e6c6b09d4b3b693b1f17",
		"signature": [
			"0x5c6a94302ef4b6d80a4c6a3eaf5ad30e11fa13aa78f7397a4f69901ceb12b7",
			"0x25bf97f481061f8abf5eb93e67eaebe6bb74dda34d7378a506f5ee2ff1daef1"
		],
		"resource_bounds": {
			"l1_gas": {
				"max_amount": "0x0",
				"max_price_per_unit": "0x10968159929e"
			},
			"l1_data_gas": {
				"max_amount": "0x120",
				"max_price_per_unit": "0x99f"
			},
			"l2_gas": {
				"max_amount": "0x1ff3ec0",
				"max_price_per_unit": "0x197aa1ce3"
			}
		},
		"tip": "0x0",
		"paymaster_data": [],
		"account_deployment_data": [],
		"nonce_data_availability_mode": "L1",
		"fee_data_availability_mode": "L1"
	   }`,
		},
		"INVOKE v3": {
			hash:    "0x76b52e17bc09064bd986ead34263e6305ef3cecfb3ae9e19b86bf4f1a1a20ea",
			network: &networks.Sepolia,
			block:   567941,
			index:   0,
			expected: `{
				"type": "INVOKE",
				"transaction_hash": "0x76b52e17bc09064bd986ead34263e6305ef3cecfb3ae9e19b86bf4f1a1a20ea",
				"version": "0x3",
				"signature": [
					"0x17bacc700df6c82682139e8e550078a5daa75dfe356577f78f7e57fd7c56245",
					"0x4eb8734727eb9412b79ba6d14ff1c9a6beb0dc0b811e3f97168c747f8d427b3"
				],
				"nonce": "0x9803",
				"resource_bounds": {
					"l1_gas": {
						"max_amount": "0x186a0",
						"max_price_per_unit": "0x2d79883d20000"
					},
					"l1_data_gas": {
						"max_amount": "0x186a0",
						"max_price_per_unit": "0x2d79883d20000"
					},
					"l2_gas": {
						"max_amount": "0x5f5e100",
						"max_price_per_unit": "0xba43b7400"
					}
				},
				"tip": "0x0",
				"paymaster_data": [],
				"sender_address": "0x745d525a3582e91299d8d7c71730ffc4b1f191f5b219d800334bc0edad0983b",
				"calldata": [
					"0x1",
					"0x4138fd51f90d171df37e9d4419c8cdb67d525840c58f8a5c347be93a1c5277d",
					"0x2468d193cd15b621b24c2a602b8dbcfa5eaa14f88416c40c09d7fd12592cb4b",
					"0x0"
				],
				"account_deployment_data": [],
				"nonce_data_availability_mode": "L1",
				"fee_data_availability_mode": "L1"
			}`,
		},
		"DEPLOY ACCOUNT v3": {
			hash:    "0x32413f8cee053089d6d7026a72e4108262ca3cfe868dd9159bc1dd160aec975",
			network: &networks.Sepolia,
			block:   571531,
			index:   6,
			expected: `{
				"transaction_hash": "0x32413f8cee053089d6d7026a72e4108262ca3cfe868dd9159bc1dd160aec975",
				"version": "0x3",
				"signature": [
					"0x3ef7f047c95592a04d4d754888dd8f125480a48dee23ee86c115d5da2a86573",
					"0x65e8661ab1526b4f8ea50b76fea1a0e82543de1eb3885e415790d7e1b5a93c7"
				],
				"nonce": "0x0",
				"resource_bounds": {
					"l1_gas": {
						"max_amount": "0x0",
						"max_price_per_unit": "0x1597b3274d88"
					},
					"l1_data_gas": {
						"max_amount": "0x210",
						"max_price_per_unit": "0x97c"
					},
					"l2_gas": {
						"max_amount": "0xe6fa0",
						"max_price_per_unit": "0x1920d1317"
					}
				},
				"tip": "0x0",
				"paymaster_data": [],
				"contract_address_salt": "0x2e94ba2293dfa45f86dfcf9952d7a33dc50ce2b00b932999fbe0844772604f3",
				"class_hash": "0x61dac032f228abef9c6626f995015233097ae253a7f72d68552db02f2971b8f",
				"constructor_calldata": [
					"0x2e94ba2293dfa45f86dfcf9952d7a33dc50ce2b00b932999fbe0844772604f3"
				],
				"type": "DEPLOY_ACCOUNT",
				"nonce_data_availability_mode": "L1",
				"fee_data_availability_mode": "L1"
			}`,
		},
		"INVOKE v3 without l1_data_gas": {
			hash:    "0x49728601e0bb2f48ce506b0cbd9c0e2a9e50d95858aa41463f46386dca489fd",
			network: &networks.Integration,
			block:   319132,
			index:   0,
			expected: `{
				"transaction_hash": "0x49728601e0bb2f48ce506b0cbd9c0e2a9e50d95858aa41463f46386dca489fd",
				"version": "0x3",
				"signature": [
					"0x71a9b2cd8a8a6a4ca284dcddcdefc6c4fd20b92c1b201bd9836e4ce376fad16",
					"0x6bef4745194c9447fdc8dd3aec4fc738ab0a560b0d2c7bf62fbf58aef3abfc5"
				],
				"nonce": "0xe97",
				"resource_bounds": {
					"l1_gas": {
						"max_amount": "0x186a0",
						"max_price_per_unit": "0x5af3107a4000"
					},
					"l1_data_gas": {
						"max_amount": "0x0",
						"max_price_per_unit": "0x0"
					},
					"l2_gas": {
						"max_amount": "0x0",
						"max_price_per_unit": "0x0"
					}
				},
				"tip": "0x0",
				"paymaster_data": [],
				"sender_address": "0x3f6f3bc663aedc5285d6013cc3ffcbc4341d86ab488b8b68d297f8258793c41",
				"calldata": [
					"0x2",
					"0x450703c32370cf7ffff540b9352e7ee4ad583af143a361155f2b485c0c39684",
					"0x27c3334165536f239cfd400ed956eabff55fc60de4fb56728b6a4f6b87db01c",
					"0x0",
					"0x4",
					"0x4c312760dfd17a954cdd09e76aa9f149f806d88ec3e402ffaf5c4926f568a42",
					"0x5df99ae77df976b4f0e5cf28c7dcfe09bd6e81aab787b19ac0c08e03d928cf",
					"0x4",
					"0x1",
					"0x5",
					"0x450703c32370cf7ffff540b9352e7ee4ad583af143a361155f2b485c0c39684",
					"0x5df99ae77df976b4f0e5cf28c7dcfe09bd6e81aab787b19ac0c08e03d928cf",
					"0x1",
					"0x7fe4fd616c7fece1244b3616bb516562e230be8c9f29668b46ce0369d5ca829",
					"0x287acddb27a2f9ba7f2612d72788dc96a5b30e401fc1e8072250940e024a587"
				],
				"account_deployment_data": [],
				"type": "INVOKE",
				"nonce_data_availability_mode": "L1",
				"fee_data_availability_mode": "L1"
			}`,
		},
		"INVOKE v3 with response flags": {
			hash:           "0x49728601e0bb2f48ce506b0cbd9c0e2a9e50d95858aa41463f46386dca489fd",
			network:        &networks.Integration,
			block:          319132,
			index:          0,
			withProofFacts: true,
			expected: `{
				"type": "INVOKE",
				"transaction_hash": "0x49728601e0bb2f48ce506b0cbd9c0e2a9e50d95858aa41463f46386dca489fd",
				"version": "0x3",
				"signature": [
					"0x71a9b2cd8a8a6a4ca284dcddcdefc6c4fd20b92c1b201bd9836e4ce376fad16",
					"0x6bef4745194c9447fdc8dd3aec4fc738ab0a560b0d2c7bf62fbf58aef3abfc5"
				],
				"nonce": "0xe97",
				"resource_bounds": {
					"l1_gas": {
						"max_amount": "0x186a0",
						"max_price_per_unit": "0x5af3107a4000"
					},
					"l1_data_gas": {
						"max_amount": "0x0",
						"max_price_per_unit": "0x0"
					},
					"l2_gas": { "max_amount": "0x0", "max_price_per_unit": "0x0" }
				},
				"tip": "0x0",
				"paymaster_data": [],
				"sender_address": "0x3f6f3bc663aedc5285d6013cc3ffcbc4341d86ab488b8b68d297f8258793c41",
				"calldata": [
					"0x2",
					"0x450703c32370cf7ffff540b9352e7ee4ad583af143a361155f2b485c0c39684",
					"0x27c3334165536f239cfd400ed956eabff55fc60de4fb56728b6a4f6b87db01c",
					"0x0",
					"0x4",
					"0x4c312760dfd17a954cdd09e76aa9f149f806d88ec3e402ffaf5c4926f568a42",
					"0x5df99ae77df976b4f0e5cf28c7dcfe09bd6e81aab787b19ac0c08e03d928cf",
					"0x4",
					"0x1",
					"0x5",
					"0x450703c32370cf7ffff540b9352e7ee4ad583af143a361155f2b485c0c39684",
					"0x5df99ae77df976b4f0e5cf28c7dcfe09bd6e81aab787b19ac0c08e03d928cf",
					"0x1",
					"0x7fe4fd616c7fece1244b3616bb516562e230be8c9f29668b46ce0369d5ca829",
					"0x287acddb27a2f9ba7f2612d72788dc96a5b30e401fc1e8072250940e024a587"
				],
				"account_deployment_data": [],
				"nonce_data_availability_mode": "L1",
				"fee_data_availability_mode": "L1",
				"proof_facts": ["0x64", "0xc8"]
			}`,
			responseFlags: rpc.ResponseFlags{IncludeProofFacts: true},
		},
		"INVOKE v3 with response flags and no proof facts": {
			hash:    "0x49728601e0bb2f48ce506b0cbd9c0e2a9e50d95858aa41463f46386dca489fd",
			network: &networks.Integration,
			block:   319132,
			index:   0,
			expected: `{
				"type": "INVOKE",
				"transaction_hash": "0x49728601e0bb2f48ce506b0cbd9c0e2a9e50d95858aa41463f46386dca489fd",
				"version": "0x3",
				"signature": [
					"0x71a9b2cd8a8a6a4ca284dcddcdefc6c4fd20b92c1b201bd9836e4ce376fad16",
					"0x6bef4745194c9447fdc8dd3aec4fc738ab0a560b0d2c7bf62fbf58aef3abfc5"
				],
				"nonce": "0xe97",
				"resource_bounds": {
					"l1_gas": {
						"max_amount": "0x186a0",
						"max_price_per_unit": "0x5af3107a4000"
					},
					"l1_data_gas": {
						"max_amount": "0x0",
						"max_price_per_unit": "0x0"
					},
					"l2_gas": { "max_amount": "0x0", "max_price_per_unit": "0x0" }
				},
				"tip": "0x0",
				"paymaster_data": [],
				"sender_address": "0x3f6f3bc663aedc5285d6013cc3ffcbc4341d86ab488b8b68d297f8258793c41",
				"calldata": [
					"0x2",
					"0x450703c32370cf7ffff540b9352e7ee4ad583af143a361155f2b485c0c39684",
					"0x27c3334165536f239cfd400ed956eabff55fc60de4fb56728b6a4f6b87db01c",
					"0x0",
					"0x4",
					"0x4c312760dfd17a954cdd09e76aa9f149f806d88ec3e402ffaf5c4926f568a42",
					"0x5df99ae77df976b4f0e5cf28c7dcfe09bd6e81aab787b19ac0c08e03d928cf",
					"0x4",
					"0x1",
					"0x5",
					"0x450703c32370cf7ffff540b9352e7ee4ad583af143a361155f2b485c0c39684",
					"0x5df99ae77df976b4f0e5cf28c7dcfe09bd6e81aab787b19ac0c08e03d928cf",
					"0x1",
					"0x7fe4fd616c7fece1244b3616bb516562e230be8c9f29668b46ce0369d5ca829",
					"0x287acddb27a2f9ba7f2612d72788dc96a5b30e401fc1e8072250940e024a587"
				],
				"account_deployment_data": [],
				"nonce_data_availability_mode": "L1",
				"fee_data_availability_mode": "L1",
				"proof_facts": []
			}`,
			responseFlags: rpc.ResponseFlags{IncludeProofFacts: true},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			client := feeder.NewTestClient(t, test.network)
			mockCtrl := gomock.NewController(t)
			t.Cleanup(mockCtrl.Finish)
			mockReader := mocks.NewMockReader(mockCtrl)
			mockSyncReader := mocks.NewMockSyncReader(mockCtrl)
			mockSyncReader.EXPECT().ReadPreConfirmedChain().Return(emptyPreConfirmedChain(t), nil)
			mockReader.EXPECT().TransactionByHash(
				gomock.Any()).DoAndReturn(func(hash *felt.TransactionHash) (core.Transaction, error) {
				tx := adaptfeedertest.Block(t, client, test.block).Transactions[test.index]
				require.Equal(t, hash, tx.Hash())
				// Mock the gateway to include proof_facts for "INVOKE v3 with response flags" test
				invokeTx, ok := tx.(*core.InvokeTransaction)
				if ok && test.withProofFacts {
					invokeTx.ProofFacts = []felt.Felt{
						felt.FromUint64[felt.Felt](100),
						felt.FromUint64[felt.Felt](200),
					}
				}
				return tx, nil
			}).Times(1)
			handler := rpc.New(mockReader, mockSyncReader, nil, nil)

			hash, err := felt.NewFromString[felt.TransactionHash](test.hash)
			require.NoError(t, err)

			res, rpcErr := handler.TransactionByHash(hash, test.responseFlags)
			require.Nil(t, rpcErr)
			resJSON, err := json.Marshal(res)
			require.NoError(t, err)
			assert.JSONEq(t, test.expected, string(resJSON))
		})
	}
}

func TestTransactionByHash_PreConfirmedBlock(t *testing.T) {
	gw := feeder.NewTestClient(t, &networks.SepoliaIntegration)
	mockCtrl := gomock.NewController(t)
	t.Cleanup(mockCtrl.Finish)
	mockReader := mocks.NewMockReader(mockCtrl)
	mockSyncReader := mocks.NewMockSyncReader(mockCtrl)
	blockNumber := uint64(11252240)
	update, err := gw.PreConfirmedBlockWithIdentifier(
		t.Context(),
		strconv.FormatUint(blockNumber, 10), "", 0,
	)
	require.NoError(t, err)
	preConfirmedFull := update.(starknet.PreConfirmedBlock)
	adaptedPreConfirmed, err := sn2core.AdaptPreConfirmedBlock(&preConfirmedFull, blockNumber)
	require.NoError(t, err)
	handler := rpc.New(mockReader, mockSyncReader, nil, nil)

	t.Run("Transaction found in pre_confirmed block", func(t *testing.T) {
		searchTxn := adaptedPreConfirmed.Block.Transactions[0]
		mockSyncReader.EXPECT().ReadPreConfirmedChain().
			Return(mustNewChain(t, &adaptedPreConfirmed), nil)
		foundTxn, err := handler.TransactionByHash(searchTxn.Hash(), rpc.ResponseFlags{})
		require.Nil(t, err)
		require.Equal(t, searchTxn.Hash(), foundTxn.Hash)
	})
}

// TestTransactionByHash_MultiplePreConfirmed verifies that TransactionByHash
// and TransactionReceiptByHash resolve a transaction living in a non-tip
// preconfirmed block by walking the full ChainReader (head+1 .. tip), not
// just the tip's transactions.
func TestTransactionByHash_MultiplePreConfirmed(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	t.Cleanup(mockCtrl.Finish)
	mockReader := mocks.NewMockReader(mockCtrl)
	mockSyncReader := mocks.NewMockSyncReader(mockCtrl)
	handler := rpc.New(mockReader, mockSyncReader, nil, nil)

	// Build a three-block preconfirmed chain (oldest=1 .. tip=3) where each
	// block holds a single, uniquely-hashed transaction with a matching
	// receipt. The chain is constructed in storage so the resulting reader
	// reflects what the live poller would expose.
	oldestPreConf := uint64(1) // canonical head at 0
	storage := preconfirmed.NewChainStorage()
	hashes := make([]*felt.TransactionHash, 3)
	receiptBlockNumbers := []uint64{1, 2, 3}
	for i, blockNumber := range receiptBlockNumbers {
		hash := felt.NewFromUint64[felt.TransactionHash](100 + uint64(i))
		hashes[i] = hash
		emptySlice := []felt.Felt{}
		block := starknet.PreConfirmedBlock{
			BlockIdentifier:  fmt.Sprintf("round-%d", blockNumber),
			Status:           "PRE_CONFIRMED",
			Timestamp:        1,
			Version:          core.Ver0_14_0.String(),
			SequencerAddress: new(felt.One[felt.Address]()),
			L1GasPrice: &starknet.GasPrice{
				PriceInWei: new(felt.One[felt.Felt]()),
				PriceInFri: new(felt.One[felt.Felt]()),
			},
			L2GasPrice: &starknet.GasPrice{
				PriceInWei: new(felt.One[felt.Felt]()),
				PriceInFri: new(felt.One[felt.Felt]()),
			},
			L1DAMode: starknet.Blob,
			L1DataGasPrice: &starknet.GasPrice{
				PriceInWei: new(felt.One[felt.Felt]()),
				PriceInFri: new(felt.One[felt.Felt]()),
			},
			Transactions: []starknet.Transaction{{
				Hash:      hash,
				Type:      starknet.TxnInvoke,
				Version:   new(felt.One[felt.TransactionVersion]()),
				CallData:  &emptySlice,
				Signature: &emptySlice,
			}},
			Receipts:              []*starknet.TransactionReceipt{{TransactionHash: hash}},
			TransactionStateDiffs: []*starknet.StateDiff{{}},
		}
		_, err := storage.ApplyUpdate(block, blockNumber, 0, oldestPreConf, nil)
		require.NoError(t, err)
	}
	chain := storage.SnapshotForBlock(oldestPreConf)
	require.Equal(t, 3, chain.Length())

	t.Run("TransactionByHash resolves tx in any block in the chain", func(t *testing.T) {
		for i, hash := range hashes {
			t.Run(fmt.Sprintf("block-%d", receiptBlockNumbers[i]), func(t *testing.T) {
				mockSyncReader.EXPECT().ReadPreConfirmedChain().Return(chain, nil)
				tx, rpcErr := handler.TransactionByHash(hash, rpc.ResponseFlags{})
				require.Nil(t, rpcErr)
				require.Equal(t, hash, tx.Hash)
			})
		}
	})

	t.Run("TransactionReceiptByHash returns receipt with owning block number", func(t *testing.T) {
		for i, hash := range hashes {
			wantBlock := receiptBlockNumbers[i]
			t.Run(fmt.Sprintf("block-%d", wantBlock), func(t *testing.T) {
				mockSyncReader.EXPECT().ReadPreConfirmedChain().Return(chain, nil)
				receipt, rpcErr := handler.TransactionReceiptByHash(hash)
				require.Nil(t, rpcErr)
				require.Equal(t, hash, receipt.Hash)
				require.Equal(t, wantBlock, receipt.BlockNumber)
			})
		}
	})
}

// TestTransactionByBlockIDAndIndex_PreConfirmedMultiBlockChain verifies that
// TransactionByBlockIDAndIndex(pre_confirmed) returns a tx from the TIP entry
// and ignores the base entry's transactions.
func TestTransactionByBlockIDAndIndex_PreConfirmedMultiBlockChain(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	t.Cleanup(mockCtrl.Finish)
	mockReader := mocks.NewMockReader(mockCtrl)
	mockSyncReader := mocks.NewMockSyncReader(mockCtrl)
	handler := rpc.New(mockReader, mockSyncReader, nil, nil)

	n := &networks.Mainnet
	client := feeder.NewTestClient(t, n)
	latestBlock := adaptfeedertest.BlockLatest(t, client)
	latestBlock.Hash = nil
	latestBlock.GlobalStateRoot = nil

	// base entry has different (unique) txs that must NOT be returned.
	baseHeader := *latestBlock.Header
	baseHeader.Number = latestBlock.Number - 1
	baseHeader.TransactionCount = 0
	baseEntry := pending.PreConfirmed{Block: &core.Block{Header: &baseHeader}}
	tipEntry := pending.NewPreConfirmed(latestBlock, nil, nil, "")

	mockSyncReader.EXPECT().RequestPreConfirmedChain().
		Return(mustNewChain(t, &baseEntry, &tipEntry), nil)

	preConfirmedID := rpc.BlockIDPreConfirmed()
	index := rand.Intn(int(latestBlock.TransactionCount))
	expected := rpc.AdaptTransaction(latestBlock.Transactions[index], false)
	got, rpcErr := handler.TransactionByBlockIDAndIndex(&preConfirmedID, index, rpc.ResponseFlags{})
	require.Nil(t, rpcErr)
	require.Equal(t, expected, got)
}

func TestTransactionByBlockIdAndIndexStoredBlockData(t *testing.T) {
	database := testutils.NewPebbleTestDB(t)
	const prunedBlockNumber uint64 = 1
	testutils.StoreBlock(t, database, prunedBlockNumber)
	testutils.WithBatch(t, database, func(batch db.Batch) error {
		return pruner.PruneBlockDataUpto(batch, prunedBlockNumber+1)
	})

	const emptyBlockNumber uint64 = 2
	emptyHeader := &core.Header{Number: emptyBlockNumber, Hash: felt.NewRandom[felt.Felt]()}
	require.NoError(t, core.WriteBlockHeader(database, emptyHeader))
	require.NoError(t, core.WriteTransactionsAndReceipts(database, emptyBlockNumber, nil, nil))

	const corruptBlockNumber uint64 = 3
	corruptData := []byte{0xff}
	require.NoError(t,
		core.BlockTransactionsBucket.RawValue().Put(database, corruptBlockNumber, &corruptData),
	)

	chain := blockchain.New(database, &networks.Mainnet)
	_, err := chain.BlockHeaderByNumber(prunedBlockNumber)
	require.NoError(t, err)
	handler := rpc.New(chain, nil, nil, nil)

	for _, tc := range []struct {
		name        string
		blockNumber uint64
		want        *jsonrpc.Error
	}{
		{"missing block", 4, rpccore.ErrBlockNotFound},
		{"pruned block with retained header", prunedBlockNumber, rpccore.ErrBlockNotFound},
		{"retained empty block", emptyBlockNumber, rpccore.ErrInvalidTxIndex},
		{"invalid stored data", corruptBlockNumber, rpccore.ErrInternal},
	} {
		t.Run(tc.name, func(t *testing.T) {
			blockID := rpc.BlockIDFromNumber(tc.blockNumber)
			txn, rpcErr := handler.TransactionByBlockIDAndIndex(&blockID, 0, rpc.ResponseFlags{})
			assert.Empty(t, txn)
			require.NotNil(t, rpcErr)
			assert.Equal(t, tc.want.Code, rpcErr.Code)
		})
	}
}

func TestTransactionHashLookupsWithOutOfRangeIndex(t *testing.T) {
	database := testutils.NewPebbleTestDB(t)
	block := testutils.StoreBlock(t, database, 1)
	require.NotEmpty(t, block.TxHashes)
	hash := block.TxHashes[0]
	location := db.BlockNumIndexKey{
		Number: block.Header.Number,
		Index:  block.Header.TransactionCount,
	}
	require.NoError(t,
		core.TransactionBlockNumbersAndIndicesByHashBucket.Put(database, hash, &location),
	)

	syncReader := mocks.NewMockSyncReader(gomock.NewController(t))
	syncReader.EXPECT().ReadPreConfirmedChain().
		Return(preconfirmed.ChainReader{}, db.ErrKeyNotFound).Times(3)
	syncReader.EXPECT().RequestPreConfirmedChain().
		Return(preconfirmed.ChainReader{}, db.ErrKeyNotFound).Times(3)
	handler := rpc.New(blockchain.New(database, &networks.Mainnet), syncReader, nil, nil)

	_, rpcErr := handler.TransactionByHash(hash, rpc.ResponseFlags{})
	require.Equal(t, rpccore.ErrTxnHashNotFound, rpcErr)

	_, rpcErr = handler.TransactionReceiptByHash(hash)
	require.Equal(t, rpccore.ErrTxnHashNotFound, rpcErr)

	_, rpcErr = handler.TransactionStatus(t.Context(), hash)
	require.Equal(t, rpccore.ErrTxnHashNotFound, rpcErr)
}

func TestTransactionByBlockIdAndIndex(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	t.Cleanup(mockCtrl.Finish)
	n := &networks.Mainnet
	mockReader := mocks.NewMockReader(mockCtrl)
	mockSyncReader := mocks.NewMockSyncReader(mockCtrl)
	client := feeder.NewTestClient(t, n)

	var latestBlockNumber uint64 = 19199
	latestBlock := adaptfeedertest.Block(t, client, 19199)
	latestBlockHash := latestBlock.Hash

	handler := rpc.New(mockReader, mockSyncReader, nil, nil)

	t.Run("empty blockchain", func(t *testing.T) {
		mockReader.EXPECT().Height().Return(uint64(0), errors.New("empty blockchain"))

		blockID := rpc.BlockIDLatest()
		txn, rpcErr := handler.TransactionByBlockIDAndIndex(&blockID, rand.Int(), rpc.ResponseFlags{})
		assert.Empty(t, txn)
		assert.Equal(t, rpccore.ErrBlockNotFound, rpcErr)
	})

	t.Run("non-existent block hash", func(t *testing.T) {
		mockReader.EXPECT().BlockNumberByHash(gomock.Any()).Return(uint64(0), db.ErrKeyNotFound)

		blockID := rpc.BlockIDFromHash(
			felt.NewFromBytes[felt.Felt]([]byte("random")),
		)
		txn, rpcErr := handler.TransactionByBlockIDAndIndex(&blockID, rand.Int(), rpc.ResponseFlags{})
		assert.Empty(t, txn)
		assert.Equal(t, rpccore.ErrBlockNotFound, rpcErr)
	})

	t.Run("non-existent block number", func(t *testing.T) {
		mockReader.EXPECT().TransactionByBlockNumberAndIndex(
			gomock.Any(), gomock.Any()).Return(nil, db.ErrKeyNotFound)
		blockID := rpc.BlockIDFromNumber(rand.Uint64())
		txn, rpcErr := handler.TransactionByBlockIDAndIndex(&blockID, rand.Int(), rpc.ResponseFlags{})
		assert.Empty(t, txn)
		assert.Equal(t, rpccore.ErrBlockNotFound, rpcErr)
	})

	t.Run("negative index", func(t *testing.T) {
		blockID := rpc.BlockIDLatest()
		txn, rpcErr := handler.TransactionByBlockIDAndIndex(&blockID, -1, rpc.ResponseFlags{})
		assert.Empty(t, txn)
		assert.Equal(t, rpccore.ErrInvalidTxIndex, rpcErr)
	})

	t.Run("invalid index", func(t *testing.T) {
		mockReader.EXPECT().Height().Return(latestBlockNumber, nil)
		mockReader.EXPECT().TransactionByBlockNumberAndIndex(
			latestBlockNumber, uint64(len(latestBlock.Transactions)),
		).Return(nil, indexed.ErrIndexOutOfBounds)

		blockID := rpc.BlockIDLatest()
		txn, rpcErr := handler.TransactionByBlockIDAndIndex(
			&blockID,
			len(latestBlock.Transactions),
			rpc.ResponseFlags{},
		)
		assert.Empty(t, txn)
		assert.Equal(t, rpccore.ErrInvalidTxIndex, rpcErr)
	})

	t.Run("blockID - latest", func(t *testing.T) {
		index := rand.Intn(int(latestBlock.TransactionCount))

		mockReader.EXPECT().Height().Return(latestBlockNumber, nil)
		mockReader.EXPECT().TransactionByBlockNumberAndIndex(latestBlockNumber,
			uint64(index)).DoAndReturn(func(number, index uint64) (core.Transaction, error) {
			return latestBlock.Transactions[index], nil
		})

		expectedTxn := rpc.AdaptTransaction(latestBlock.Transactions[index], false)
		blockID := rpc.BlockIDLatest()
		actualTxn, rpcErr := handler.TransactionByBlockIDAndIndex(&blockID, index, rpc.ResponseFlags{})
		require.Nil(t, rpcErr)
		require.Equal(t, expectedTxn, actualTxn)
	})

	t.Run("blockID - hash", func(t *testing.T) {
		index := rand.Intn(int(latestBlock.TransactionCount))

		mockReader.EXPECT().BlockNumberByHash(latestBlockHash).Return(latestBlock.Number, nil)
		mockReader.EXPECT().TransactionByBlockNumberAndIndex(latestBlockNumber,
			uint64(index)).DoAndReturn(func(number, index uint64) (core.Transaction, error) {
			return latestBlock.Transactions[index], nil
		})

		expectedTxn := rpc.AdaptTransaction(latestBlock.Transactions[index], false)
		blockID := rpc.BlockIDFromHash(latestBlock.Hash)
		actualTxn, rpcErr := handler.TransactionByBlockIDAndIndex(&blockID, index, rpc.ResponseFlags{})
		require.Nil(t, rpcErr)
		require.Equal(t, expectedTxn, actualTxn)
	})

	t.Run("blockID - number", func(t *testing.T) {
		index := rand.Intn(int(latestBlock.TransactionCount))

		mockReader.EXPECT().TransactionByBlockNumberAndIndex(latestBlockNumber,
			uint64(index)).DoAndReturn(func(number, index uint64) (core.Transaction, error) {
			return latestBlock.Transactions[index], nil
		})

		expectedTxn := rpc.AdaptTransaction(latestBlock.Transactions[index], false)
		blockID := rpc.BlockIDFromNumber(latestBlockNumber)
		actualTxn, rpcErr := handler.TransactionByBlockIDAndIndex(&blockID, index, rpc.ResponseFlags{})
		require.Nil(t, rpcErr)
		require.Equal(t, expectedTxn, actualTxn)
	})

	t.Run("blockID - l1_accepted", func(t *testing.T) {
		index := rand.Intn(int(latestBlock.TransactionCount))

		mockReader.EXPECT().L1Head().Return(
			core.L1Head{
				BlockNumber: latestBlockNumber,
				BlockHash:   latestBlockHash,
				StateRoot:   latestBlock.GlobalStateRoot,
			},
			nil,
		)
		mockReader.EXPECT().Height().Return(latestBlockNumber, nil)
		mockReader.EXPECT().TransactionByBlockNumberAndIndex(latestBlockNumber,
			uint64(index)).DoAndReturn(func(number, index uint64) (core.Transaction, error) {
			return latestBlock.Transactions[index], nil
		})

		expectedTxn := rpc.AdaptTransaction(latestBlock.Transactions[index], false)
		blockID := rpc.BlockIDL1Accepted()
		actualTxn, rpcErr := handler.TransactionByBlockIDAndIndex(&blockID, index, rpc.ResponseFlags{})
		require.Nil(t, rpcErr)
		require.Equal(t, expectedTxn, actualTxn)
	})

	t.Run("blockID - l1_accepted bounded to chain height when L1 is ahead", func(t *testing.T) {
		index := rand.Intn(int(latestBlock.TransactionCount))

		mockReader.EXPECT().L1Head().Return(
			core.L1Head{
				BlockNumber: latestBlockNumber + 10,
				BlockHash:   latestBlockHash,
				StateRoot:   latestBlock.GlobalStateRoot,
			},
			nil,
		)
		mockReader.EXPECT().Height().Return(latestBlockNumber, nil)
		mockReader.EXPECT().TransactionByBlockNumberAndIndex(latestBlockNumber,
			uint64(index)).DoAndReturn(func(number, index uint64) (core.Transaction, error) {
			return latestBlock.Transactions[index], nil
		})

		expectedTxn := rpc.AdaptTransaction(latestBlock.Transactions[index], false)
		blockID := rpc.BlockIDL1Accepted()
		actualTxn, rpcErr := handler.TransactionByBlockIDAndIndex(&blockID, index, rpc.ResponseFlags{})
		require.Nil(t, rpcErr)
		require.Equal(t, expectedTxn, actualTxn)
	})

	t.Run("blockID - pre_confirmed", func(t *testing.T) {
		latestBlock.Hash = nil
		latestBlock.GlobalStateRoot = nil
		preConfirmed := pending.NewPreConfirmed(latestBlock, nil, nil, "")
		mockSyncReader.EXPECT().RequestPreConfirmedChain().
			Return(mustNewChain(t, &preConfirmed), nil).Times(2)
		blockID := rpc.BlockIDPreConfirmed()

		t.Run("invalid index", func(t *testing.T) {
			invalidIndex := len(preConfirmed.Block.Transactions)

			actualTxn, rpcErr := handler.TransactionByBlockIDAndIndex(
				&blockID,
				invalidIndex,
				rpc.ResponseFlags{},
			)
			require.Equal(t, rpcErr, rpccore.ErrInvalidTxIndex)
			require.Empty(t, actualTxn)
		})

		t.Run("valid index", func(t *testing.T) {
			index := rand.Intn(int(latestBlock.TransactionCount))
			expectedTxn := rpc.AdaptTransaction(latestBlock.Transactions[index], false)

			actualTxn, rpcErr := handler.TransactionByBlockIDAndIndex(
				&blockID,
				index,
				rpc.ResponseFlags{},
			)
			require.Nil(t, rpcErr)
			require.Equal(t, expectedTxn, actualTxn)
		})
	})

	t.Run("response flags", func(t *testing.T) {
		network := &networks.Sepolia
		client := feeder.NewTestClient(t, network)
		invokeTx := adaptfeedertest.Block(t, client, 5508517).Transactions[5]
		require.IsType(t, &core.InvokeTransaction{}, invokeTx)
		invokeTxCore := invokeTx.(*core.InvokeTransaction)

		mockReader := mocks.NewMockReader(mockCtrl)
		mockSyncReader := mocks.NewMockSyncReader(mockCtrl)
		blockID := rpc.BlockIDFromNumber(1)
		mockReader.EXPECT().TransactionByBlockNumberAndIndex(uint64(1), uint64(0)).
			Return(invokeTxCore, nil).AnyTimes()
		mockReader.EXPECT().Network().Return(network).AnyTimes()
		h := rpc.New(mockReader, mockSyncReader, nil, log.NewNopZapLogger())

		t.Run("WithResponseFlag", func(t *testing.T) {
			tx, rpcErr := h.TransactionByBlockIDAndIndex(
				&blockID,
				0,
				rpc.ResponseFlags{IncludeProofFacts: true},
			)
			require.Nil(t, rpcErr)
			require.NotEmpty(t, tx)
			require.NotNil(t, tx.ProofFacts)
			require.Equal(t, len(invokeTxCore.ProofFacts), len(*tx.ProofFacts))
		})
		t.Run("WithoutResponseFlag", func(t *testing.T) {
			tx, rpcErr := h.TransactionByBlockIDAndIndex(&blockID, 0, rpc.ResponseFlags{})
			require.Nil(t, rpcErr)
			require.NotEmpty(t, tx)
			require.Nil(t, tx.ProofFacts)
		})

		blockID2 := rpc.BlockIDFromNumber(2)
		mockReader.EXPECT().TransactionByBlockNumberAndIndex(uint64(2), uint64(0)).
			Return(invokeTxCore, nil)
		t.Run("WithResponseFlag and empty proof facts", func(t *testing.T) {
			tx, rpcErr := h.TransactionByBlockIDAndIndex(
				&blockID2,
				0,
				rpc.ResponseFlags{IncludeProofFacts: true},
			)
			require.Nil(t, rpcErr)
			require.NotEmpty(t, tx)
			require.NotNil(t, tx.ProofFacts)
			require.Empty(t, *tx.ProofFacts)
		})
	})
}

// A receipt with no events must marshal "events" as an empty JSON array, not null.
// AdaptReceipt reinterprets receipt.Events ([]*core.Event) as []*rpc.Event via unsafe
// pointer aliasing, so a nil slice would marshal to `null` without the nil -> []*Event{}
// guard. Fixtures built through adaptfeeder/sn2core always wrap events in a non-nil slice
// (utils.NonNilSlice), so no other test exercises this branch.
func TestAdaptReceiptNilEventsMarshalsAsEmptyArray(t *testing.T) {
	txn := &core.InvokeTransaction{
		TransactionHash: new(felt.Zero[felt.TransactionHash]()),
		Version:         felt.NewFromUint64[felt.TransactionVersion](1),
	}
	receipt := &core.TransactionReceipt{
		Fee:             new(felt.Zero[felt.Felt]()),
		Events:          nil,
		TransactionHash: txn.TransactionHash,
	}

	got, err := json.Marshal(rpc.AdaptReceipt(receipt, txn, rpc.TxnAcceptedOnL2))
	require.NoError(t, err)
	assert.Contains(t, string(got), `"events":[]`)
	assert.NotContains(t, string(got), `"events":null`)
}

func TestTransactionReceiptByHash(t *testing.T) {
	type testCase struct {
		description    string
		network        *networks.Network
		expected       *rpc.TransactionReceiptWithBlockInfo
		preConfirmedFn func(t *testing.T, block *core.Block) *pending.PreConfirmed
		l1Head         core.L1Head
	}

	emptyPreConfirmedFunc := func(t *testing.T, block *core.Block) *pending.PreConfirmed {
		return &pending.PreConfirmed{
			Block: &core.Block{
				Header: &core.Header{
					Number: block.Number + 1,
				},
			},
		}
	}

	preConfirmedFunc := func(t *testing.T, block *core.Block) *pending.PreConfirmed {
		return &pending.PreConfirmed{
			Block: &core.Block{
				Header: &core.Header{
					Number:           block.Number,
					TransactionCount: block.TransactionCount,
					EventCount:       block.EventCount,
				},
				Transactions: block.Transactions,
				Receipts:     block.Receipts,
			},
		}
	}

	testCases := []testCase{
		{
			description: "receipt accepted on l2",
			network:     &networks.Mainnet,
			expected: readTestData[*rpc.TransactionReceiptWithBlockInfo](
				t,
				"transactions/receipt_accepted_on_l2.json",
			),
			preConfirmedFn: emptyPreConfirmedFunc,
			l1Head:         core.L1Head{BlockNumber: 0},
		},
		{
			description: "receipt accepted on l1",
			network:     &networks.Mainnet,
			expected: readTestData[*rpc.TransactionReceiptWithBlockInfo](
				t,
				"transactions/receipt_accepted_on_l1.json",
			),
			preConfirmedFn: emptyPreConfirmedFunc,
			l1Head:         core.L1Head{BlockNumber: math.MaxUint64},
		},
		{
			description: "receipt pre confirmed",
			network:     &networks.Mainnet,
			expected: readTestData[*rpc.TransactionReceiptWithBlockInfo](
				t,
				"transactions/receipt_pre_confirmed.json",
			),
			preConfirmedFn: preConfirmedFunc,
			l1Head:         core.L1Head{BlockNumber: 0},
		},
		{
			description: "receipt reverted",
			network:     &networks.Integration,
			expected: readTestData[*rpc.TransactionReceiptWithBlockInfo](
				t,
				"transactions/receipt_reverted.json",
			),
			preConfirmedFn: emptyPreConfirmedFunc,
			l1Head:         core.L1Head{BlockNumber: 0},
		},
		{
			description: "receipt invoke v3",
			network:     &networks.Integration,
			expected: readTestData[*rpc.TransactionReceiptWithBlockInfo](
				t,
				"transactions/receipt_invoke_v3.json",
			),
			preConfirmedFn: emptyPreConfirmedFunc,
			l1Head:         core.L1Head{BlockNumber: 0},
		},
		{
			description: "receipt non empty da",
			network:     &networks.SepoliaIntegration,
			expected: readTestData[*rpc.TransactionReceiptWithBlockInfo](
				t,
				"transactions/receipt_non_empty_da.json",
			),
			preConfirmedFn: emptyPreConfirmedFunc,
			l1Head:         core.L1Head{BlockNumber: 0},
		},
		{
			description: "receipt deploy",
			network:     &networks.Mainnet,
			expected: readTestData[*rpc.TransactionReceiptWithBlockInfo](
				t,
				"transactions/receipt_deploy.json",
			),
			preConfirmedFn: emptyPreConfirmedFunc,
			l1Head:         core.L1Head{BlockNumber: 0},
		},
	}

	for _, test := range testCases {
		t.Run(test.description, func(t *testing.T) {
			expected := test.expected

			mockCtrl := gomock.NewController(t)
			t.Cleanup(mockCtrl.Finish)

			mockReader := mocks.NewMockReader(mockCtrl)
			mockSyncReader := mocks.NewMockSyncReader(mockCtrl)

			handler := rpc.New(mockReader, mockSyncReader, nil, nil)

			client := feeder.NewTestClient(t, test.network)
			loadedBlock := adaptfeedertest.Block(t, client, expected.BlockNumber)
			var transaction core.Transaction
			var transactionIndex int
			// find the transaction in the block
			for i, tx := range loadedBlock.Transactions {
				if tx.Hash().Equal(expected.Hash) {
					transaction = tx
					transactionIndex = i
					break
				}
			}
			require.NotNil(t, transaction, "transaction not found on expected block")

			preConfirmed := test.preConfirmedFn(t, loadedBlock)
			_, err := preConfirmed.ReceiptByHash(transaction.Hash())
			if err != nil {
				// receipt belongs to a canonical block: the stored pre_confirmed chain
				// misses, the store answers and the pre_confirmed chain is never requested
				mockSyncReader.EXPECT().ReadPreConfirmedChain().Return(mustNewChain(t, preConfirmed), nil)
				mockReader.EXPECT().BlockNumberAndIndexByTxHash(
					expected.Hash,
				).Return(expected.BlockNumber, uint64(transactionIndex), nil)
				mockReader.EXPECT().TransactionAndReceiptByBlockNumberAndIndex(
					expected.BlockNumber, uint64(transactionIndex),
				).Return(
					transaction,
					*loadedBlock.Receipts[transactionIndex],
					expected.BlockHash,
					nil,
				)
				mockReader.EXPECT().L1Head().Return(test.l1Head, nil)
			} else {
				// receipt lives in the stored pre_confirmed chain, which answers on its own
				mockSyncReader.EXPECT().ReadPreConfirmedChain().Return(mustNewChain(t, preConfirmed), nil)
			}

			receipt, rpcErr := handler.TransactionReceiptByHash(expected.Hash)
			require.Nil(t, rpcErr)
			require.Equal(t, *expected, receipt)
		})
	}
}

func TestTransactionReceiptByHash_NotFound(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	t.Cleanup(mockCtrl.Finish)

	mockReader := mocks.NewMockReader(mockCtrl)
	mockSyncReader := mocks.NewMockSyncReader(mockCtrl)
	handler := rpc.New(mockReader, mockSyncReader, nil, nil)

	txHash := felt.NewFromBytes[felt.TransactionHash]([]byte("random hash"))
	// The finalised store is read again after the pre_confirmed miss.
	mockReader.EXPECT().BlockNumberAndIndexByTxHash(
		txHash,
	).Return(uint64(0), uint64(0), db.ErrKeyNotFound).Times(2)
	mockSyncReader.EXPECT().ReadPreConfirmedChain().
		Return(preconfirmed.ChainReader{}, db.ErrKeyNotFound)
	mockSyncReader.EXPECT().RequestPreConfirmedChain().
		Return(preconfirmed.ChainReader{}, db.ErrKeyNotFound)

	tx, rpcErr := handler.TransactionReceiptByHash(txHash)
	assert.Empty(t, tx)
	assert.Equal(t, rpccore.ErrTxnHashNotFound, rpcErr)
}

func TestAddTransactionUnmarshal(t *testing.T) {
	tests := map[string]string{
		"deploy account v3": `{
			"type": "DEPLOY_ACCOUNT",
			"version": "0x3",
			"signature": [
				"0x73c0e0fe22d6e82187b84e06f33644f7dc6edce494a317bfcdd0bb57ab862fa",
				"0x6119aa7d091eac96f07d7d195f12eff9a8786af85ddf41028428ee8f510e75e"
			],
			"nonce": "0x0",
			"contract_address_salt": "0x510b540d51c06e1539cbc42e93a37cbef534082c75a3991179cfac83da67fdb",
			"constructor_calldata": [
				"0x33434ad846cdd5f23eb73ff09fe6fddd568284a0fb7d1be20ee482f044dabe2",
				"0x79dc0da7c54b95f10aa182ad0a46400db63156920adb65eca2654c0945a463",
				"0x2",
				"0x510b540d51c06e1539cbc42e93a37cbef534082c75a3991179cfac83da67fdb",
				"0x0"
			],
			"class_hash": "0x25ec026985a3bf9d0cc1fe17326b245dfdc3ff89b8fde106542a3ea56c5a918",
			"resource_bounds": {
				"l1_gas": {
					"max_amount": "0x6fde2b4eb000",
					"max_price_per_unit": "0x6fde2b4eb000"
				},
				"l2_gas": {
					"max_amount": "0x6fde2b4eb000",
					"max_price_per_unit": "0x6fde2b4eb000"
				}
			},
			"tip": "0x0",
			"paymaster_data": [],
			"nonce_data_availability_mode": "L1",
			"fee_data_availability_mode": "L2"
		}`,
	}

	for description, txJSON := range tests {
		t.Run(description, func(t *testing.T) {
			tx := rpc.BroadcastedTransaction{}
			require.NoError(t, json.Unmarshal([]byte(txJSON), &tx))
		})
	}
}

func TestAddTransaction(t *testing.T) {
	txWithoutClass := func(
		network *networks.Network, blockNumber uint64, index int,
	) rpc.BroadcastedTransaction {
		client := feeder.NewTestClient(t, network)
		tx := adaptfeedertest.Block(t, client, blockNumber).Transactions[index]
		return rpc.BroadcastedTransaction{
			Transaction: rpc.AdaptCoreTransaction(tx),
		}
	}
	tests := map[string]struct {
		txn          rpc.BroadcastedTransaction
		expectedJSON string
	}{
		"invoke v3": {
			txn: txWithoutClass(&networks.Integration, 319132, 0),
			expectedJSON: `{
				"transaction_hash": "0x49728601e0bb2f48ce506b0cbd9c0e2a9e50d95858aa41463f46386dca489fd",
				"version": "0x3",
				"signature": [
				  "0x71a9b2cd8a8a6a4ca284dcddcdefc6c4fd20b92c1b201bd9836e4ce376fad16",
				  "0x6bef4745194c9447fdc8dd3aec4fc738ab0a560b0d2c7bf62fbf58aef3abfc5"
				],
				"nonce": "0xe97",
				"nonce_data_availability_mode": 0,
				"fee_data_availability_mode": 0,
				"resource_bounds": {
					"L1_GAS": {
					"max_amount": "0x186a0",
					"max_price_per_unit": "0x5af3107a4000"
				  },
					"L1_DATA_GAS": {
					"max_amount": "0x0",
					"max_price_per_unit": "0x0"
				  },
				  "L2_GAS": {
					"max_amount": "0x0",
					"max_price_per_unit": "0x0"
					}
				},
				"tip": "0x0",
				"paymaster_data": [],
				"sender_address": "0x3f6f3bc663aedc5285d6013cc3ffcbc4341d86ab488b8b68d297f8258793c41",
				"calldata": [
				  "0x2",
				  "0x450703c32370cf7ffff540b9352e7ee4ad583af143a361155f2b485c0c39684",
				  "0x27c3334165536f239cfd400ed956eabff55fc60de4fb56728b6a4f6b87db01c",
				  "0x0",
				  "0x4",
				  "0x4c312760dfd17a954cdd09e76aa9f149f806d88ec3e402ffaf5c4926f568a42",
				  "0x5df99ae77df976b4f0e5cf28c7dcfe09bd6e81aab787b19ac0c08e03d928cf",
				  "0x4",
				  "0x1",
				  "0x5",
				  "0x450703c32370cf7ffff540b9352e7ee4ad583af143a361155f2b485c0c39684",
				  "0x5df99ae77df976b4f0e5cf28c7dcfe09bd6e81aab787b19ac0c08e03d928cf",
				  "0x1",
				  "0x7fe4fd616c7fece1244b3616bb516562e230be8c9f29668b46ce0369d5ca829",
				  "0x287acddb27a2f9ba7f2612d72788dc96a5b30e401fc1e8072250940e024a587"
				],
				"account_deployment_data": [],
				"type": "INVOKE_FUNCTION"
			  }`,
		},
		"declare v3": {
			txn: func() rpc.BroadcastedTransaction {
				tx := txWithoutClass(&networks.Sepolia, 570000, 6)
				tx.ContractClass = &rpc.ContractClass{
					SierraProgram:        []felt.Felt{},
					ContractClassVersion: "0.1.0",
					EntryPoints: rpc.ContractClassEntryPoints{
						Constructor: []rpc.ContractClassEntryPoint{},
						External:    []rpc.ContractClassEntryPoint{},
						L1Handler:   []rpc.ContractClassEntryPoint{},
					},
				}
				return tx
			}(),
			expectedJSON: `{
				"transaction_hash": "0x30c852c522274765e1d681bc8a84ce7c41118370ef2ba7d18a427ed29f5b155",
				"version": "0x3",
				"signature": [
					"0x5c6a94302ef4b6d80a4c6a3eaf5ad30e11fa13aa78f7397a4f69901ceb12b7",
					"0x25bf97f481061f8abf5eb93e67eaebe6bb74dda34d7378a506f5ee2ff1daef1"
				],
				"nonce": "0x2b",
				"nonce_data_availability_mode": 0,
				"fee_data_availability_mode": 0,
				"resource_bounds": {
					"L1_GAS": {
						"max_amount": "0x0",
						"max_price_per_unit": "0x10968159929e"
					},
					"L1_DATA_GAS": {
						"max_amount": "0x120",
						"max_price_per_unit": "0x99f"
					},
					"L2_GAS": {
						"max_amount": "0x1ff3ec0",
						"max_price_per_unit": "0x197aa1ce3"
					}
				},
				"tip": "0x0",
				"paymaster_data": [],
				"sender_address": "0x36d67ab362562a97f9fba8a1051cf8e37ff1a1449530fb9f1f0e32ac2da7d06",
				"class_hash": "0x224518978adb773cfd4862a894e9d333192fbd24bc83841dc7d4167c09b89c5",
				"compiled_class_hash": "0x6ff9f7df06da94198ee535f41b214dce0b8bafbdb45e6c6b09d4b3b693b1f17",
				"account_deployment_data": [],
				"type": "DECLARE",
				"contract_class": {
					"sierra_program": "H4sIAAAJbogE/wADAPz/W10KAwBE0mhwAwAAAA==",
					"contract_class_version": "0.1.0",
					"entry_points_by_type": {
						"CONSTRUCTOR": [],
						"EXTERNAL": [],
						"L1_HANDLER": []
					}
				}
			}`,
		},
		"deploy account v3": {
			txn: txWithoutClass(&networks.Sepolia, 571531, 6),
			expectedJSON: `{
				"transaction_hash": "0x32413f8cee053089d6d7026a72e4108262ca3cfe868dd9159bc1dd160aec975",
				"version": "0x3",
				"signature": [
					"0x3ef7f047c95592a04d4d754888dd8f125480a48dee23ee86c115d5da2a86573",
					"0x65e8661ab1526b4f8ea50b76fea1a0e82543de1eb3885e415790d7e1b5a93c7"
				],
				"nonce": "0x0",
				"nonce_data_availability_mode": 0,
				"fee_data_availability_mode": 0,
				"resource_bounds": {
					"L1_GAS": {
						"max_amount": "0x0",
						"max_price_per_unit": "0x1597b3274d88"
					},
					"L1_DATA_GAS": {
						"max_amount": "0x210",
						"max_price_per_unit": "0x97c"
					},
					"L2_GAS": {
						"max_amount": "0xe6fa0",
						"max_price_per_unit": "0x1920d1317"
					}
				},
				"tip": "0x0",
				"paymaster_data": [],
				"contract_address_salt": "0x2e94ba2293dfa45f86dfcf9952d7a33dc50ce2b00b932999fbe0844772604f3",
				"class_hash": "0x61dac032f228abef9c6626f995015233097ae253a7f72d68552db02f2971b8f",
				"constructor_calldata": [
					"0x2e94ba2293dfa45f86dfcf9952d7a33dc50ce2b00b932999fbe0844772604f3"
				],
				"type": "DEPLOY_ACCOUNT"
			  }`,
		},
		"invoke v3 with proof_facts": {
			txn: func() rpc.BroadcastedTransaction {
				base := createBaseInvokeTransactionV3()
				base.ProofFacts = []felt.Felt{
					felt.FromUint64[felt.Felt](100),
					felt.FromUint64[felt.Felt](200),
				}
				return rpc.BroadcastedTransaction{
					Transaction: rpc.AdaptCoreTransaction(&base),
					Proof:       "AAAAAQAAAAIAAAAD",
				}
			}(),
			expectedJSON: `{
				"transaction_hash": "0x3039",
				"version": "0x3",
				"signature": [
					"0x1",
					"0x1"
				],
				"nonce": "0x1",
				"nonce_data_availability_mode": 0,
				"fee_data_availability_mode": 0,
				"resource_bounds": {
					"L1_GAS": {
						"max_amount": "0x1",
						"max_price_per_unit": "0x1"
					},
					"L1_DATA_GAS": {
						"max_amount": "0x1",
						"max_price_per_unit": "0x1"
					},
					"L2_GAS": {
						"max_amount": "0x0",
						"max_price_per_unit": "0x0"
					}
				},
				"tip": "0x0",
				"paymaster_data": [],
				"sender_address": "0x1",
				"calldata": [],
				"account_deployment_data": [],
				"type": "INVOKE_FUNCTION",
				"proof": "AAAAAQAAAAIAAAAD",
				"proof_facts": ["0x64", "0xc8"]
			}`,
		},
	}

	for description, test := range tests {
		t.Run(description, func(t *testing.T) {
			mockCtrl := gomock.NewController(t)
			t.Cleanup(mockCtrl.Finish)

			mockGateway := mocks.NewMockGateway(mockCtrl)
			mockGateway.
				EXPECT().
				AddTransaction(gomock.Any(), gomock.Any()).
				Do(func(_ context.Context, txnJSON json.RawMessage) error {
					assert.JSONEq(t, test.expectedJSON, string(txnJSON))
					gatewayTx := starknet.Transaction{}
					// Ensure the Starknet transaction can be unmarshaled properly.
					require.NoError(t, json.Unmarshal(txnJSON, &gatewayTx))
					return nil
				}).
				Return(json.RawMessage(`{
					"transaction_hash": "0x1",
					"address": "0x2",
					"class_hash": "0x3"
				}`), nil).
				Times(1)

			handler := rpc.New(nil, nil, nil, log.NewNopZapLogger())
			_, rpcErr := handler.AddTransaction(t.Context(), new(test.txn))
			require.Equal(t, rpcErr.Code, rpccore.ErrInternal.Code)

			handler = handler.WithGateway(mockGateway)
			got, rpcErr := handler.AddTransaction(t.Context(), new(test.txn))
			require.Nil(t, rpcErr)
			require.Equal(t, rpc.AddTxResponse{
				TransactionHash: felt.FromUint64[felt.TransactionHash](0x1),
				ContractAddress: felt.NewFromUint64[felt.Address](0x2),
				ClassHash:       felt.NewFromUint64[felt.ClassHash](0x3),
			}, got)
		})
	}

	t.Run("gateway returns expected errors", func(t *testing.T) {
		errorTests := []struct {
			name          string
			gatewayError  *gateway.Error
			expectedError *jsonrpc.Error
		}{
			{
				name:          "InsufficientResourcesForValidate error",
				gatewayError:  &gateway.Error{Code: gateway.InsufficientResourcesForValidate},
				expectedError: rpccore.ErrInsufficientResourcesForValidate,
			},
			{
				name:          "InsufficientAccountBalance error",
				gatewayError:  &gateway.Error{Code: gateway.InsufficientAccountBalance},
				expectedError: rpccore.ErrInsufficientAccountBalanceV0_8,
			},
			{
				name:          "FeeBelowMinimum error",
				gatewayError:  &gateway.Error{Code: gateway.FeeBelowMinimum},
				expectedError: rpccore.ErrFeeBelowMinimum,
			},
			{
				name:          "ReplacementTransactionUnderPriced error",
				gatewayError:  &gateway.Error{Code: gateway.ReplacementTransactionUnderPriced},
				expectedError: rpccore.ErrReplacementTransactionUnderPriced,
			},
			{
				name: "InvalidTransactionNonce error",
				gatewayError: &gateway.Error{
					Code:    gateway.InvalidTransactionNonce,
					Message: "Expected: 2176, got: 845.",
				},
				expectedError: rpccore.ErrInvalidTransactionNonce.
					CloneWithData("Expected: 2176, got: 845."),
			},
			{
				name: "InvalidTransactionNonce error as ErrValidationFailure",
				gatewayError: &gateway.Error{
					Code: gateway.ValidateFailure,
					Message: "StarknetError { code: KnownErrorCode(InvalidTransactionNonce)," +
						" message: 'Invalid transaction nonce. Expected: 2176, got: 845.' }",
				},
				expectedError: rpccore.ErrInvalidTransactionNonce.
					CloneWithData(
						"StarknetError { code: KnownErrorCode(InvalidTransactionNonce)," +
							" message: 'Invalid transaction nonce. Expected: 2176, got: 845.' }",
					),
			},
			{
				name: "Invalid Proof error",
				gatewayError: &gateway.Error{
					Code: gateway.InvalidProof,
				},
				expectedError: rpccore.ErrInvalidProof,
			},
		}

		for _, tc := range errorTests {
			t.Run(tc.name, func(t *testing.T) {
				mockCtrl := gomock.NewController(t)
				t.Cleanup(mockCtrl.Finish)

				mockGateway := mocks.NewMockGateway(mockCtrl)
				mockGateway.
					EXPECT().
					AddTransaction(gomock.Any(), gomock.Any()).
					Return(nil, tc.gatewayError)

				handler := rpc.New(nil, nil, nil, log.NewNopZapLogger()).WithGateway(mockGateway)
				addTxRes, rpcErr := handler.AddTransaction(
					t.Context(),
					new(tests["invoke v3"].txn),
				)

				require.Equal(t, tc.expectedError, rpcErr)
				require.Zero(t, addTxRes)
			})
		}
	})

	t.Run("AddTransaction publishes to receivedTxFeed when enabled", func(t *testing.T) {
		mockCtrl := gomock.NewController(t)
		t.Cleanup(mockCtrl.Finish)

		mockReader := mocks.NewMockReader(mockCtrl)
		n := &networks.Sepolia
		mockReader.EXPECT().Network().Return(n).AnyTimes()

		receivedTxHub := broadcaster.New[core.Transaction](
			broadcaster.WithKind(broadcastertestutils.Kind()),
		)
		subscribable := receivedTxHub.NewSubscribable(broadcaster.LagPolicyDrop[core.Transaction])
		sub := subscribable.Subscribe()
		defer sub.Unsubscribe()
		recv := sub.Recv()

		client := feeder.NewTestClient(t, n)

		tx := adaptfeedertest.Block(t, client, 5508517).Transactions[5]

		broadcastedTxn := rpc.BroadcastedTransaction{
			Transaction: rpc.AdaptTransaction(tx, false),
		}

		mockGateway := mocks.NewMockGateway(mockCtrl)
		mockGateway.
			EXPECT().
			AddTransaction(gomock.Any(), gomock.Any()).
			Return(json.RawMessage(fmt.Sprintf(`{
				"transaction_hash": "%s"
			}`, tx.Hash().String())), nil).
			Times(1)

		handler := rpc.New(mockReader, nil, nil, log.NewNopZapLogger()).
			WithReceivedTransactionHub(receivedTxHub).
			WithGateway(mockGateway)

		_, rpcErr := handler.AddTransaction(t.Context(), &broadcastedTxn)
		require.Nil(t, rpcErr)

		// Verify transaction was published to feed with the correct hash
		select {
		case receivedTxn := <-recv:
			require.NotNil(t, receivedTxn)
			require.Equal(t, tx.Hash(), receivedTxn.Hash())
		case <-time.After(1 * time.Second):
			t.Fatal("Expected transaction to be published to feed")
		}
	})
}

func TestTransactionStatus(t *testing.T) {
	mainnetClient := feeder.NewTestClient(t, &networks.Mainnet)

	block := adaptfeedertest.BlockLatest(t, mainnetClient)
	tx := block.Transactions[0]
	targetTxnHash := tx.Hash()
	type testCase struct {
		description    string
		network        *networks.Network
		txHash         *felt.TransactionHash
		expectedStatus rpc.TransactionStatus
		expectedErr    *jsonrpc.Error
		setupMocks     func(
			mockReader *mocks.MockReader,
			mockSyncReader *mocks.MockSyncReader,
		)
	}
	preConfirmedPlaceHolder := pending.PreConfirmed{
		Block: &core.Block{
			Header: &core.Header{
				Number: block.Number + 1,
			},
		},
	}
	// A store hit after the stored pre_confirmed chain misses never requests the chain.
	mockFoundInDB := func(mockReader *mocks.MockReader, mockSyncReader *mocks.MockSyncReader) {
		mockSyncReader.EXPECT().ReadPreConfirmedChain().
			Return(mustNewChain(t, &preConfirmedPlaceHolder), nil)
		mockReader.EXPECT().BlockNumberAndIndexByTxHash(
			tx.Hash(),
		).Return(block.Number, uint64(0), nil)
		mockReader.EXPECT().TransactionExecutionStatusByBlockNumberAndIndex(
			block.Number, uint64(0),
		).Return(core.TransactionExecutionStatus{
			Reverted:     block.Receipts[0].Reverted,
			RevertReason: block.Receipts[0].RevertReason,
		}, nil)
	}

	mockNotFound := func(
		mockReader *mocks.MockReader,
		mockSyncReader *mocks.MockSyncReader,
	) {
		// The finalised store is read again after the pre_confirmed miss.
		mockReader.EXPECT().BlockNumberAndIndexByTxHash(
			gomock.Any(),
		).Return(uint64(0), uint64(0), db.ErrKeyNotFound).Times(2)
		mockSyncReader.EXPECT().
			ReadPreConfirmedChain().
			Return(mustNewChain(t, &preConfirmedPlaceHolder), nil)
		mockSyncReader.EXPECT().
			RequestPreConfirmedChain().
			Return(mustNewChain(t, &preConfirmedPlaceHolder), nil).
			Times(1)
	}

	mockFoundInDBReverted := func(
		mockReader *mocks.MockReader,
		mockSyncReader *mocks.MockSyncReader,
	) {
		mockSyncReader.EXPECT().ReadPreConfirmedChain().
			Return(mustNewChain(t, &preConfirmedPlaceHolder), nil)
		mockReader.EXPECT().BlockNumberAndIndexByTxHash(
			tx.Hash(),
		).Return(block.Number, uint64(0), nil)
		mockReader.EXPECT().TransactionExecutionStatusByBlockNumberAndIndex(
			block.Number, uint64(0),
		).Return(core.TransactionExecutionStatus{
			Reverted:     true,
			RevertReason: "some revert reason",
		}, nil)
	}

	testCases := []testCase{
		{
			description: "status ACCEPTED_ON_L2",
			network:     &networks.Mainnet,
			txHash:      targetTxnHash,
			expectedStatus: rpc.TransactionStatus{
				Finality:  rpc.TxnStatusAcceptedOnL2,
				Execution: rpc.TxnSuccess,
			},
			setupMocks: func(mockReader *mocks.MockReader, mockSyncReader *mocks.MockSyncReader) {
				mockFoundInDB(mockReader, mockSyncReader)
				mockReader.EXPECT().L1Head().Return(core.L1Head{BlockNumber: 0}, nil)
			},
		},
		{
			description: "status ACCEPTED_ON_L2 REVERTED",
			network:     &networks.Mainnet,
			txHash:      targetTxnHash,
			expectedStatus: rpc.TransactionStatus{
				Finality:      rpc.TxnStatusAcceptedOnL2,
				Execution:     rpc.TxnFailure,
				FailureReason: "some revert reason",
			},
			setupMocks: func(mockReader *mocks.MockReader, mockSyncReader *mocks.MockSyncReader) {
				mockFoundInDBReverted(mockReader, mockSyncReader)
				mockReader.EXPECT().L1Head().Return(core.L1Head{BlockNumber: 0}, nil)
			},
		},
		{
			description: "status ACCEPTED_ON_L1",
			network:     &networks.Mainnet,
			txHash:      targetTxnHash,
			expectedStatus: rpc.TransactionStatus{
				Finality:  rpc.TxnStatusAcceptedOnL1,
				Execution: rpc.TxnSuccess,
			},
			setupMocks: func(mockReader *mocks.MockReader, mockSyncReader *mocks.MockSyncReader) {
				mockFoundInDB(mockReader, mockSyncReader)
				mockReader.EXPECT().L1Head().Return(core.L1Head{BlockNumber: math.MaxUint64}, nil)
			},
		},
		{
			description: "status PRE_CONFIRMED",
			network:     &networks.Mainnet,
			txHash:      targetTxnHash,
			expectedStatus: rpc.TransactionStatus{
				Finality:  rpc.TxnStatusPreConfirmed,
				Execution: rpc.TxnSuccess,
			},
			setupMocks: func(_ *mocks.MockReader, mockSyncReader *mocks.MockSyncReader) {
				// The stored pre_confirmed chain answers on its own.
				mockSyncReader.EXPECT().ReadPreConfirmedChain().Return(mustNewChain(t,
					&pending.PreConfirmed{
						Block: &core.Block{
							Header: &core.Header{
								Number: block.Number,
							},
							Transactions: block.Transactions,
							Receipts:     block.Receipts,
						},
					}), nil,
				)
			},
		},
		{
			description: "not found localy - ACCEPTED_ON_L1 from feeder",
			network:     &networks.Mainnet,
			txHash: felt.NewUnsafeFromString[felt.TransactionHash](
				"0xf1d99fb97509e0dfc425ddc2a8c5398b74231658ca58b6f8da92f39cb739e",
			),
			expectedStatus: rpc.TransactionStatus{
				Finality:  rpc.TxnStatusAcceptedOnL1,
				Execution: rpc.TxnSuccess,
			},
			setupMocks: mockNotFound,
		},
		{
			description: "not found localy - ACCEPTED_ON_L2 from feeder",
			network:     &networks.Mainnet,
			txHash: felt.NewUnsafeFromString[felt.TransactionHash](
				"0x6c40890743aa220b10e5ee68cef694c5c23cc2defd0dbdf5546e687f9982ab1",
			),
			expectedStatus: rpc.TransactionStatus{
				Finality:  rpc.TxnStatusAcceptedOnL2,
				Execution: rpc.TxnSuccess,
			},
			setupMocks: mockNotFound,
		},
		{
			description: "transaction not found",
			network:     &networks.Mainnet,
			txHash:      felt.NewUnsafeFromString[felt.TransactionHash]("0xFF00FF00"),
			expectedErr: rpccore.ErrTxnHashNotFound,
			setupMocks:  mockNotFound,
		},
		{
			// RPCv10 does not have REJECTED status.
			// For historical queries return not found error instead.
			description: "REJECTED historical txn found in feeder",
			network:     &networks.SepoliaIntegration,
			txHash:      felt.NewUnsafeFromString[felt.TransactionHash]("0x1111"),
			expectedErr: rpccore.ErrTxnHashNotFound,
			setupMocks:  mockNotFound,
		},
	}
	for _, test := range testCases {
		t.Run(test.description, func(t *testing.T) {
			mockCtrl := gomock.NewController(t)
			t.Cleanup(mockCtrl.Finish)

			client := feeder.NewTestClient(t, test.network)
			mockReader := mocks.NewMockReader(mockCtrl)
			mockSyncReader := mocks.NewMockSyncReader(mockCtrl)
			test.setupMocks(mockReader, mockSyncReader)

			handler := rpc.New(mockReader, mockSyncReader, nil, nil).WithFeeder(client)

			status, rpcErr := handler.TransactionStatus(t.Context(), test.txHash)
			require.Equal(t, test.expectedErr, rpcErr)
			require.Equal(t, test.expectedStatus, status)
		})
	}
}

// TestTransactionStatus_PreConfirmedMultiBlockChain verifies that
// TransactionStatus reports PRE_CONFIRMED for a tx living in a non-tip entry
// of the pre_confirmed chain (poller has multiple blocks queued).
func TestTransactionStatus_PreConfirmedMultiBlockChain(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	t.Cleanup(mockCtrl.Finish)

	mainnetClient := feeder.NewTestClient(t, &networks.Mainnet)
	block := adaptfeedertest.BlockLatest(t, mainnetClient)
	tx := block.Transactions[0]
	hash := tx.Hash()

	// Base entry holds the target tx; tip entry has unrelated content.
	baseEntry := &pending.PreConfirmed{
		Block: &core.Block{
			Header:       &core.Header{Number: block.Number},
			Transactions: block.Transactions,
			Receipts:     block.Receipts,
		},
	}
	tipEntry := &pending.PreConfirmed{
		Block: &core.Block{Header: &core.Header{Number: block.Number + 1}},
	}

	mockReader := mocks.NewMockReader(mockCtrl)
	mockSyncReader := mocks.NewMockSyncReader(mockCtrl)
	mockSyncReader.EXPECT().ReadPreConfirmedChain().
		Return(mustNewChain(t, baseEntry, tipEntry), nil)

	handler := rpc.New(mockReader, mockSyncReader, nil, nil).WithFeeder(mainnetClient)
	status, rpcErr := handler.TransactionStatus(t.Context(), hash)
	require.Nil(t, rpcErr)
	require.Equal(t, rpc.TxnStatusPreConfirmed, status.Finality)
}

func TestSubmittedTransactionsCache(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	t.Cleanup(mockCtrl.Finish)

	logger := log.NewNopZapLogger()
	network := networks.Integration

	client := feeder.NewTestClient(t, &network)

	cacheSize := uint(5)
	cacheEntryTimeOut := time.Second

	txnToAdd := createBaseInvokeTransactionV3()

	broadcastedTxn := &rpc.BroadcastedTransaction{
		Transaction: rpc.AdaptCoreTransaction(&txnToAdd),
	}

	var gatewayResponse struct {
		TransactionHash *felt.TransactionHash `json:"transaction_hash"`
	}

	gatewayResponse.TransactionHash = txnToAdd.TransactionHash
	rawGatewayResponse, err := json.Marshal(gatewayResponse)
	require.NoError(t, err)

	mockReader := mocks.NewMockReader(mockCtrl)
	mockSyncReader := mocks.NewMockSyncReader(mockCtrl)
	mockGateway := mocks.NewMockGateway(mockCtrl)
	mockGateway.
		EXPECT().
		AddTransaction(gomock.Any(), gomock.Any()).
		Return(rawGatewayResponse, nil).
		Times(2)

	preConfirmedPlaceHolder := pending.PreConfirmed{
		Block: &core.Block{
			Header: &core.Header{
				Number: 1,
			},
		},
	}
	t.Run("transaction not found in db and feeder but found in cache", func(t *testing.T) {
		submittedTransactionCache := rpccore.NewTransactionCache(cacheEntryTimeOut, cacheSize)
		fakeClock := make(chan time.Time, 1)
		defer close(fakeClock)
		submittedTransactionCache.WithTicker(fakeClock)
		ctx := t.Context()
		go func() {
			err := submittedTransactionCache.Run(ctx)
			require.NoError(t, err)
		}()

		handler := rpc.New(mockReader, mockSyncReader, nil, logger).
			WithFeeder(client).
			WithGateway(mockGateway).
			WithSubmittedTransactionsCache(submittedTransactionCache)

		res, err := handler.AddTransaction(ctx, broadcastedTxn)
		require.Nil(t, err)
		mockReader.EXPECT().BlockNumberAndIndexByTxHash(
			&res.TransactionHash,
		).Return(uint64(0), uint64(0), db.ErrKeyNotFound).Times(2)
		mockSyncReader.EXPECT().
			ReadPreConfirmedChain().
			Return(mustNewChain(t, &preConfirmedPlaceHolder), nil)
		mockSyncReader.EXPECT().
			RequestPreConfirmedChain().
			Return(mustNewChain(t, &preConfirmedPlaceHolder), nil).
			Times(1)

		status, err := handler.TransactionStatus(ctx, &res.TransactionHash)
		require.Nil(t, err)
		require.Equal(t, rpc.TxnStatusReceived, status.Finality)
		require.Equal(t, rpc.UnknownExecution, status.Execution)
	})

	t.Run("transaction not found in db and feeder, found in cache but expired", func(t *testing.T) {
		submittedTransactionCache := rpccore.NewTransactionCache(cacheEntryTimeOut, cacheSize)
		fakeClock := make(chan time.Time, 1)
		defer close(fakeClock)
		submittedTransactionCache.WithTicker(fakeClock)
		ctx := t.Context()
		go func() {
			err := submittedTransactionCache.Run(ctx)
			require.NoError(t, err)
		}()

		handler := rpc.New(mockReader, mockSyncReader, nil, logger).
			WithFeeder(client).
			WithGateway(mockGateway).
			WithSubmittedTransactionsCache(submittedTransactionCache)

		res, err := handler.AddTransaction(ctx, broadcastedTxn)
		require.Nil(t, err)
		mockReader.EXPECT().BlockNumberAndIndexByTxHash(
			&res.TransactionHash,
		).Return(uint64(0), uint64(0), db.ErrKeyNotFound).Times(2)
		mockSyncReader.EXPECT().
			ReadPreConfirmedChain().
			Return(mustNewChain(t, &preConfirmedPlaceHolder), nil)
		mockSyncReader.EXPECT().
			RequestPreConfirmedChain().
			Return(mustNewChain(t, &preConfirmedPlaceHolder), nil).
			Times(1)

		// Expire cache entry
		for range rpccore.NumTimeBuckets {
			fakeClock <- time.Now()
		}
		status, err := handler.TransactionStatus(ctx, &res.TransactionHash)
		require.Equal(t, rpccore.ErrTxnHashNotFound, err)
		require.Empty(t, status)
	})
}

func TestAdaptBroadcastedTransactionValidation(t *testing.T) {
	network := &networks.Sepolia

	t.Run("RejectProofForNonInvoke", func(t *testing.T) {
		broadcastedTxn := &rpc.BroadcastedTransaction{
			Transaction: rpc.Transaction{
				Type:    rpc.TxnDeclare,
				Version: felt.NewFromUint64[felt.TransactionVersion](3),
				Signature: &felt.Slice[felt.Felt]{
					felt.FromUint64[felt.Felt](0x1),
				},
				Nonce:         felt.NewFromUint64[felt.Felt](0x1),
				SenderAddress: felt.NewFromUint64[felt.Address](0x1),
			},
			Proof: "AAAAAQAAAAIAAAAD",
		}

		err := validate.Struct(broadcastedTxn)
		require.Error(
			t,
			err,
			"validation should fail because proof_facts are excluded unless Type is INVOKE",
		)
	})

	t.Run("RejectProofFactsForNonInvoke", func(t *testing.T) {
		broadcastedTxn := &rpc.BroadcastedTransaction{
			Transaction: rpc.Transaction{
				Type:    rpc.TxnDeclare,
				Version: felt.NewFromUint64[felt.TransactionVersion](3),
				Signature: &felt.Slice[felt.Felt]{
					felt.FromUint64[felt.Felt](0x1),
				},
				Nonce:         felt.NewFromUint64[felt.Felt](0x1),
				SenderAddress: felt.NewFromUint64[felt.Address](0x1),
				ProofFacts:    &[]felt.Felt{felt.FromUint64[felt.Felt](100)},
			},
		}

		err := validate.Struct(broadcastedTxn)
		require.Error(
			t,
			err,
			"validation should fail because proof_facts are excluded unless Type is INVOKE",
		)
	})

	base := createBaseInvokeTransactionV3()
	correctBroadcastedTxn := &rpc.BroadcastedTransaction{
		Transaction: rpc.AdaptCoreTransaction(&base),
	}

	t.Run("RejectInvalidProofFormatOnInvoke", func(t *testing.T) {
		correctBroadcastedTxn.Proof = core.Base64("not-valid-base64")

		err := validate.Struct(correctBroadcastedTxn)
		require.Error(
			t,
			err,
			"validation should fail for non-base64 proof value",
		)
	})

	t.Run("AcceptEmptyProofOnInvoke", func(t *testing.T) {
		correctBroadcastedTxn.Proof = core.Base64("")

		err := validate.Struct(correctBroadcastedTxn)
		require.NoError(
			t,
			err,
			"validation should pass for INVOKE with empty proof",
		)
	})

	t.Run("AcceptInvokeV3WithProofAndProofFacts", func(t *testing.T) {
		correctBroadcastedTxn.Proof = core.Base64("AAAAAQAAAAIAAAAD")
		correctBroadcastedTxn.ProofFacts = &[]felt.Felt{felt.FromUint64[felt.Felt](100)}

		err := validate.Struct(correctBroadcastedTxn.Transaction)
		require.NoError(t,
			err,
			"validation should pass for valid INVOKE v3 transaction",
		)

		err = validate.Struct(correctBroadcastedTxn)
		require.NoError(
			t,
			err,
			"validation should pass for INVOKE v3 transaction with proof and proof_facts",
		)

		_, err = rpc.AdaptBroadcastedTransactionToCore(
			t.Context(),
			correctBroadcastedTxn,
			nil,
			network,
		)
		require.NoError(
			t,
			err,
			"adaptation should succeed for valid INVOKE v3 with proof and proof_facts",
		)
	})
}

func createBaseInvokeTransactionV3() core.InvokeTransaction {
	return core.InvokeTransaction{
		TransactionHash: felt.NewFromUint64[felt.TransactionHash](12345),
		Version:         felt.NewFromUint64[felt.TransactionVersion](3),
		TransactionSignature: []felt.Felt{
			felt.FromUint64[felt.Felt](0x1),
			felt.FromUint64[felt.Felt](0x1),
		},
		Nonce:       felt.NewFromUint64[felt.Felt](0x1),
		NonceDAMode: core.DAModeL1,
		FeeDAMode:   core.DAModeL1,
		ResourceBounds: map[core.Resource]core.ResourceBounds{
			core.ResourceL1Gas: {
				MaxAmount:       0x1,
				MaxPricePerUnit: felt.NewFromUint64[felt.Felt](0x1),
			},
			core.ResourceL1DataGas: {
				MaxAmount:       0x1,
				MaxPricePerUnit: felt.NewFromUint64[felt.Felt](0x1),
			},
			core.ResourceL2Gas: {
				MaxAmount:       0,
				MaxPricePerUnit: new(felt.Zero[felt.Felt]()),
			},
		},
		Tip:                   0,
		PaymasterData:         []felt.Felt{},
		SenderAddress:         felt.NewFromUint64[felt.Address](0x1),
		CallData:              []felt.Felt{},
		AccountDeploymentData: []felt.Felt{},
	}
}

func TestTransactionValidation(t *testing.T) {
	const invalidInvokeV3 = `{
		"type": "INVOKE",
		"sender_address": "0xf9e998b2853e6d01f3ae3c598c754c1b9a7bd398fec7657de022f3b778679",
		"calldata": [
			"0x1",
			"0x41a78e741e5af2fec34b695679bc6891742439f7afb8484ecd7766661ad02bf",
			"0x1987cbd17808b9a23693d4de7e246a443cfe37e6e7fbaeabd7d7e6532b07c3d",
			"0x4",
			"0x16342ade8a7cc8296920731bc34b5a6530f5ee1dc1bfd3cc83cb3f519d6530a",
			"0x65d7d6a3cd92f5d836fc410db222801cf70c6966bf5c0dc4d25699def10f4e9",
			"0x1",
			"0x0"
		],
		"version": "0x3",
		"signature": [],
		"nonce": "0x00000000000000000000000000000000000000000000000000000000000077d8",
		"resource_bounds": {
			"l2_gas": {
				"max_amount": "0x0",
				"max_price_per_unit": "0x0"
			},
			"l1_gas": {
				"max_amount": "0x0",
				"max_price_per_unit": "0x0"
			}
		},
		"tip": "0x0",
		"paymaster_data": [],
		"nonce_data_availability_mode": "L1",
		"fee_data_availability_mode": "L1",
		"account_deployment_data": []
	}`
	const validInvokeV3 = `{
		"type": "INVOKE",
		"sender_address": "0xf9e998b2853e6d01f3ae3c598c754c1b9a7bd398fec7657de022f3b778679",
		"calldata": [
			"0x1",
			"0x41a78e741e5af2fec34b695679bc6891742439f7afb8484ecd7766661ad02bf",
			"0x1987cbd17808b9a23693d4de7e246a443cfe37e6e7fbaeabd7d7e6532b07c3d",
			"0x4",
			"0x16342ade8a7cc8296920731bc34b5a6530f5ee1dc1bfd3cc83cb3f519d6530a",
			"0x65d7d6a3cd92f5d836fc410db222801cf70c6966bf5c0dc4d25699def10f4e9",
			"0x1",
			"0x0"
		],
		"version": "0x3",
		"signature": [],
		"nonce": "0x00000000000000000000000000000000000000000000000000000000000077d8",
		"resource_bounds": {
			"l2_gas": {
				"max_amount": "0x0",
				"max_price_per_unit": "0x0"
			},
			"l1_gas": {
				"max_amount": "0x0",
				"max_price_per_unit": "0x0"
			},
			"l1_data_gas": {
			"max_amount": "0x0",
				"max_price_per_unit": "0x0"
			}
		},
		"tip": "0x0",
		"paymaster_data": [],
		"nonce_data_availability_mode": "L1",
		"fee_data_availability_mode": "L1",
		"account_deployment_data": []
	}`
	const invokeV1 = `{
		"type": "INVOKE",
		"sender_address": "0x4a7876e03402cf253efdb3b17c760ee7349c7ec2876059b83ec2c92ca451e16",
		"calldata": [
			"0x1",
			"0x3745ab04a431fc02871a139be6b93d9260b0ff3e779ad9c8b377183b23109f1",
			"0x6a26462a114fa5e0c0e6b9cd8442c79e1ad560232e65427e16de301eb99b89",
			"0x0"
		],
		"max_fee": "0x0",
		"version": "0x100000000000000000000000000000001",
		"signature": [],
		"nonce": "0x34f6"
	}`

	tests := []struct {
		name        string
		txnJSON     string
		wantErr     bool
		expectedErr []string
	}{
		{
			name:    "invalid v3 - resource_bounds not fully populated",
			txnJSON: invalidInvokeV3,
			wantErr: true,
			expectedErr: []string{
				"'L1DataGas' failed on the 'required' tag",
			},
		},
		{
			name:        "valid v3 - resource_bounds fully populated",
			txnJSON:     validInvokeV3,
			wantErr:     false,
			expectedErr: []string{},
		},
		{
			name:    "valid v1 - rejected as not supported",
			txnJSON: invokeV1,
			wantErr: true,
			expectedErr: []string{
				"'Version' failed on the 'version_0x3' tag",
				"'ResourceBounds' failed on the 'required' tag",
				"'Tip' failed on the 'required' tag",
				"'PaymasterData' failed on the 'required' tag",
				"'AccountDeploymentData' failed on the 'required_if' tag",
				"'NonceDAMode' failed on the 'required' tag",
				"'FeeDAMode' failed on the 'required' tag",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var txn rpc.Transaction
			require.NoError(t, json.Unmarshal([]byte(tt.txnJSON), &txn))

			err := validate.Struct(txn)
			if tt.wantErr {
				for _, line := range tt.expectedErr {
					assert.ErrorContains(t, err, line, "")
				}
			} else {
				assert.NoError(t, err, "Expected validation to pass, but it failed")
			}
		})
	}
}

func TestResourceBoundsValidation(t *testing.T) {
	t.Parallel()
	v := rpc.Validator()

	validBounds := rpc.ResourceBounds{
		// max uint64
		MaxAmount: felt.NewUnsafeFromString[felt.Felt]("0xffffffffffffffff"),
		// max uint128
		MaxPricePerUnit: felt.NewUnsafeFromString[felt.Felt]("0xffffffffffffffffffffffffffffffff"),
	}

	t.Run("valid bounds", func(t *testing.T) {
		t.Parallel()
		assert.NoError(t, v.Struct(validBounds))
	})

	t.Run("max_amount exceeds uint64", func(t *testing.T) {
		t.Parallel()
		b := validBounds
		b.MaxAmount = felt.NewUnsafeFromString[felt.Felt]("0x10000000000000000")
		assert.Error(t, v.Struct(b))
	})

	t.Run("max_price_per_unit exceeds uint128", func(t *testing.T) {
		t.Parallel()
		b := validBounds
		b.MaxPricePerUnit = felt.NewUnsafeFromString[felt.Felt]("0x100000000000000000000000000000000")
		assert.Error(t, v.Struct(b))
	})
}

// TestContractClassToGatewayPayload verifies the gateway-payload encoder
// produces a JSON object whose sierra_program field, after base64-decode +
// gzip-decompress + JSON-unmarshal, round-trips back to the original
// []felt.Felt slice, and whose other fields match the input ContractClass.
// The encoder is on the hot path of declare submissions; this test guards
// against regressions when its internals are tuned for performance.
func TestContractClassToGatewayPayload(t *testing.T) {
	t.Run("nil class", func(t *testing.T) {
		out, err := rpc.ContractClassToGatewayPayload(nil)
		require.NoError(t, err)
		require.Equal(t, []byte{}, out)
	})

	t.Run("round-trip", func(t *testing.T) {
		//nolint:lll // File path
		const sierraPath = "../../clients/feeder/testdata/sepolia/class/0x3cc90db763e736ca9b6c581ea4008408842b1a125947ab087438676a7e40b7b.json"
		abs, err := filepath.Abs(sierraPath)
		require.NoError(t, err)
		raw, err := os.ReadFile(abs)
		require.NoError(t, err)

		var class rpc.ContractClass
		require.NoError(t, json.Unmarshal(raw, &class))
		require.NotEmpty(t, class.SierraProgram, "fixture has empty sierra_program")

		out, err := rpc.ContractClassToGatewayPayload(&class)
		require.NoError(t, err)

		var decoded struct {
			SierraProgram        string                       `json:"sierra_program"`
			ContractClassVersion string                       `json:"contract_class_version"`
			EntryPoints          rpc.ContractClassEntryPoints `json:"entry_points_by_type"`
			ABI                  string                       `json:"abi,omitempty"`
		}
		require.NoError(t, json.Unmarshal(out, &decoded), "encoder output must be valid JSON")

		require.Equal(t, class.ContractClassVersion, decoded.ContractClassVersion)
		require.Equal(t, class.EntryPoints, decoded.EntryPoints)
		require.Equal(t, class.ABI, decoded.ABI)

		sierraJSON, err := compression.Gzip64Decode(decoded.SierraProgram, compression.NoLimit)
		require.NoError(t, err, "sierra_program must be gzip+base64 encoded")

		var roundTripped []felt.Felt
		require.NoError(t, json.Unmarshal(sierraJSON, &roundTripped))
		require.Equal(t, class.SierraProgram, roundTripped)
	})
}

// handlerWithBlockCommittedMidRequest returns a handler whose store and pre_confirmed
// chain behave as the node does when the block holding the returned block's transactions
// is committed while a request for one of them is in flight.
// In other words, we want to make sure that data in disk is not available until data in memory
// (pre-confirmed data) is requested, which is the only pre-confirmed read that can wait for the
// commit. This simulates the real world race of data moving from the pre-confirmed chain to
// disk just before being read. If the node doesn't check the disk after reading the
// pre-confirmed (or doesn't check it at all), then the handler would never retured the actual
// data, exposing the race.
func handlerWithBlockCommittedMidRequest(t *testing.T) (*rpc.Handler, *core.Block) {
	t.Helper()
	client := feeder.NewTestClient(t, &networks.Mainnet)
	block := adaptfeedertest.BlockLatest(t, client)
	txn := block.Transactions[0]
	txHash := txn.Hash()
	pastBlock := &pending.PreConfirmed{
		Block: &core.Block{Header: &core.Header{Number: block.Number + 1}},
	}

	mockCtrl := gomock.NewController(t)
	t.Cleanup(mockCtrl.Finish)
	mockReader := mocks.NewMockReader(mockCtrl)
	mockSyncReader := mocks.NewMockSyncReader(mockCtrl)

	// The stored chain predates the transaction, so the read does not find it either.
	mockSyncReader.EXPECT().ReadPreConfirmedChain().
		Return(mustNewChain(t, pastBlock), nil).AnyTimes()
	committed := false
	mockSyncReader.EXPECT().RequestPreConfirmedChain().
		DoAndReturn(func() (preconfirmed.ChainReader, error) {
			committed = true
			return mustNewChain(t, pastBlock), nil
		}).AnyTimes()
	mockReader.EXPECT().TransactionByHash(txn.Hash()).
		DoAndReturn(func(*felt.TransactionHash) (core.Transaction, error) {
			if !committed {
				return nil, db.ErrKeyNotFound
			}
			return txn, nil
		}).AnyTimes()
	mockReader.EXPECT().BlockNumberAndIndexByTxHash(txHash).
		DoAndReturn(func(*felt.TransactionHash) (uint64, uint64, error) {
			if !committed {
				return 0, 0, db.ErrKeyNotFound
			}
			return block.Number, 0, nil
		}).AnyTimes()
	mockReader.EXPECT().TransactionAndReceiptByBlockNumberAndIndex(block.Number, uint64(0)).
		Return(txn, *block.Receipts[0], block.Hash, nil).AnyTimes()
	mockReader.EXPECT().TransactionExecutionStatusByBlockNumberAndIndex(block.Number, uint64(0)).
		Return(core.TransactionExecutionStatus{}, nil).AnyTimes()
	mockReader.EXPECT().L1Head().Return(core.L1Head{}, db.ErrKeyNotFound).AnyTimes()

	return rpc.New(mockReader, mockSyncReader, nil, nil), block
}

// TestTransactionByHash_BlockCommittedMidRequest: a transaction that moves from the
// pre_confirmed chain into the store while the request is in flight must still be
// returned, whichever source the handler reads first.
func TestTransactionByHash_BlockCommittedMidRequest(t *testing.T) {
	handler, block := handlerWithBlockCommittedMidRequest(t)
	hash := block.Transactions[0].Hash()

	got, rpcErr := handler.TransactionByHash(hash, rpc.ResponseFlags{})
	require.Nil(t, rpcErr)
	require.Equal(t, hash, got.Hash)
}

// TestTransactionReceiptByHash_BlockCommittedMidRequest: same race as
// TestTransactionByHash_BlockCommittedMidRequest, for receipts. The block is committed by
// the time any answer is produced, so the receipt reports ACCEPTED_ON_L2.
func TestTransactionReceiptByHash_BlockCommittedMidRequest(t *testing.T) {
	handler, block := handlerWithBlockCommittedMidRequest(t)
	hash := block.Transactions[0].Hash()

	got, rpcErr := handler.TransactionReceiptByHash(hash)
	require.Nil(t, rpcErr)
	require.Equal(t, hash, got.Hash)
	require.Equal(t, rpc.TxnAcceptedOnL2, got.FinalityStatus)
}

// TestTransactionStatus_BlockCommittedMidRequest: same race as
// TestTransactionByHash_BlockCommittedMidRequest, for the local half of TransactionStatus.
// With no feeder client, a transaction lost between the two views would surface as
// ErrTxnHashNotFound.
func TestTransactionStatus_BlockCommittedMidRequest(t *testing.T) {
	handler, block := handlerWithBlockCommittedMidRequest(t)
	hash := block.Transactions[0].Hash()

	status, rpcErr := handler.TransactionStatus(t.Context(), hash)
	require.Nil(t, rpcErr)
	require.Equal(t, rpc.TxnStatusAcceptedOnL2, status.Finality)
}
