---
title: RPC Sync
description: "Juno's configuration options, settable by flag, environment variable, or YAML file, with defaults."
---

# RPC Sync

Use the `--rpc-sync-url` flag to sync from any other RPC compliant node. Make sure that this is a node that you **trust** since the feature has basic protections (same as when syncing from the Feeder Gateway) but there is a **strong assumption** that the linked node is well behaved.

The linked URL should support JSON-RPC v0.10 (_examples:_ `http://<host>:6060/v0_10` or `ws://<host>:6061/v0_10`). 

Note that Feeder Gateway will be still used to some degree:
 - When invoking a transaction through the node, it will be forwarded to the Feeder Gateway.
 - Once the node is synced, it will start fetching pre-confirmed blocks directly from the Feeder Gateway.

Additionally, gateway timeouts (set via `--gw-timeouts` or the `/feeder/timeouts` endpoint) are shared between the linked node and the Feeder Gateway. 

```bash
./build/juno --network sepolia \
   --rpc-sync-url http://<host>:6060/v0_10 \
   --db-path /var/lib/juno
```

## Behaviour

Once Juno starts, it will check that the linked RPC node serves the expected network (`mainnet` or `sepolia`), that it supports RPC v0.10 and that the node is not pruned, otherwise, it will refuses to start. It is possible for the RPC Sync to work with a pruned node, but we **highly recommend** to link with a node with a full database.

Once those initial checks are done, the node will proceed to make RPC requests to the linked node until it is fully synced. Once full sync status is reached, behaviour will 
change based on the RPC sync **mode** used.

## RPC Sync Mode

Use the `--rpc-sync-mode` flag to alter how the node behaves towards its linked node.

- The (default) `follow` mode syncs all of its blocks from the linked RPC node. For _example_, when you have multiple nodes, only one connects to the feeder gateway to fetch the latest blocks, and all the other nodes sync from that one. In this setup, only one node loads the feeder gateway.
- The `catch-up` mode behaves similar to `follow` except that when it stores the latest block contained in the linked node, it **switches back** to syncing from the Feeder Gateway for the rest of the run. For _example_, when one node is a few days behind other nodes in the same setup, it can quickly catch up from any of them and then switch to normal Feeder Gateway syncing.

```bash
./build/juno --network sepolia \
    --rpc-sync-url http://<host>:6060/v0_10 \
    --rpc-sync-mode catch-up \
    --db-path /var/lib/juno
```
