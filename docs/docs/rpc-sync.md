---
title: RPC Sync
description: "Sync a Juno node from a trusted Starknet JSON-RPC node."
---

# RPC Sync

Use the `--rpc-sync-url` flag to sync from any other RPC-compliant node. Make sure that this is a node that you **trust**: the feature has basic protections (the same as when syncing from the Feeder Gateway), but there is a **strong assumption** that the linked node is well behaved.

The URL should point to a JSON-RPC v0.10 endpoint (_examples:_ `http://<host>:6060/v0_10` or `ws://<host>:6061/v0_10`).

Note that the Feeder Gateway will still be used to some degree:
- When a transaction is sent through the node, it will be forwarded to the Feeder Gateway.
- Once the node is synced, it will start fetching pre-confirmed blocks directly from the Feeder Gateway.

Additionally, gateway timeouts (set via `--gw-timeouts` or the `/feeder/timeouts` endpoint) are shared between the linked node and the Feeder Gateway.

```bash
./build/juno --network sepolia \
    --rpc-sync-url http://<host>:6060/v0_10 \
    --db-path /var/lib/juno
```

## Behaviour

Once Juno starts, it will check that the linked RPC node serves the expected network (`mainnet` or `sepolia`), that it supports RPC v0.10 and that it has not pruned the next block Juno needs; otherwise, Juno will refuse to start. It is possible for RPC Sync to work with a pruned node that still has the blocks Juno needs, but we **highly recommend** linking to a node with a full database.

Once these initial checks are done, the node will proceed to make RPC requests to the linked node until it is fully synced. Once it is fully synced, its behaviour will depend on the RPC Sync **mode** used.

## RPC Sync Mode

Use the `--rpc-sync-mode` flag to change how the node behaves towards its linked node.

- In the `follow` mode (the default), the node syncs all of its blocks from the linked RPC node. For _example_, when you have multiple nodes, only one needs to connect to the Feeder Gateway to fetch the latest blocks, and all the other nodes can sync from that one. In this setup, only one node puts load on the Feeder Gateway.
- The `catch-up` mode behaves similarly to `follow`, except that once the node has stored the latest block held by the linked node, it **switches back** to syncing from the Feeder Gateway for the rest of the run. For _example_, when one node is a few days behind the other nodes in the same setup, it can quickly catch up from any of them and then switch to normal Feeder Gateway syncing.

```bash
./build/juno --network sepolia \
    --rpc-sync-url http://<host>:6060/v0_10 \
    --rpc-sync-mode catch-up \
    --db-path /var/lib/juno
```
