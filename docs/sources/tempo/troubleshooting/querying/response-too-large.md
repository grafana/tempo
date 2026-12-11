---
title: Response larger than the max
description: Troubleshoot response larger than the max error message
weight: 477
aliases:
- ../operations/troubleshooting/response-too-large/ # https://grafana.com/docs/tempo/<TEMPO_VERSION>/operations/troubleshooting/response-too-large/
- ../response-too-large/ # https://grafana.com/docs/tempo/<TEMPO_VERSION>/troubleshooting/response-too-large/
---

# Response larger than the max

The error message is similar to the following:

```
500 Internal Server Error Body: response larger than the max (<size> vs <limit>)
```

This error indicates that the response received or sent is too large.
This can happen in multiple places, but it's most commonly seen in the query path,
with messages between the querier and the query frontend.

## Understand the reported sizes

Some gRPC errors report a size that's exactly one byte larger than the limit, for example `larger than max (104857601 vs. 104857600)`.
This isn't an off-by-one error in Tempo or in your configuration.
To detect an oversized message, gRPC reads up to the limit plus one byte, and then reports that count.
The message is larger than the limit, but the reported size isn't the real message size.
Newer versions of gRPC omit the first number and report only `larger than max <limit>`.

## Solutions

Tempo components communicate via gRPC.
If you encounter errors related to the maximum message size,
you can adjust a few settings.

### Query frontend streaming responses

For gRPC streaming search, tag, and TraceQL metrics responses, the query frontend can split streamed diffs and final responses into smaller packets.
Use `query_frontend.max_grpc_streaming_packet_size` to set the target packet size in bytes.
The default is `1048576` bytes, or 1 MiB.

```yaml
query_frontend:
  max_grpc_streaming_packet_size: 1048576
```

This setting applies to gRPC streaming responses from the query frontend.
It doesn't increase the process-wide gRPC message limit for other Tempo component communication.

### Tempo server (general)

Tempo components communicate with each other via gRPC requests.
To increase the maximum message size, you can increase the gRPC message size limit in the server block.

```yaml
server:
  grpc_server_max_recv_msg_size: <size>
  grpc_server_max_send_msg_size: <size>
```

The server config block is not synchronized across components.
Most likely you will need to increase the message size limit in multiple components.

### Querier

Additionally, querier workers can be configured to use a larger message size limit.

```yaml
querier:
    frontend_worker:
        grpc_client_config:
            max_send_msg_size: <size>
```

### Live-store client

Queriers read recent data from live-stores.
When a live-store returns a response larger than the querier accepts, the query fails with an error similar to the following:

```
error querying live-stores in Querier.FindTraceByID: rpc error: code = ResourceExhausted desc = grpc: received message after decompression larger than max <limit>
```

The `querier.frontend_worker` settings only apply to the connection between the querier and the query frontend.
They don't change the limit for the connection between the querier and live-stores.
To increase that limit, set `max_recv_msg_size` in the `live_store_client` block on the queriers.
The default is `104857600` bytes, or 100 MiB.

```yaml
live_store_client:
  grpc_client_config:
    max_recv_msg_size: <size>
```

Live-stores also need to be able to send the larger response.
Increase `server.grpc_server_max_send_msg_size` on the live-stores if needed.

### Ingestion

Lastly, message size is also limited in ingestion and can be modified in the distributor block.

```yaml
distributor:
  receivers:
    otlp:
      protocols:
        grpc:
          max_recv_msg_size_mib: <size>
```
