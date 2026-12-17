/**
 * Bounded live tool output buffer helper for Agent store.
 */

import { formatBytes } from "./dom.js";

const LIVE_HEAD_BYTES = 4096;
const LIVE_TAIL_BYTES = 3584;
const LIVE_LIMIT_BYTES = 8192;
const utf8Encoder = new TextEncoder();
const utf8Decoder = new TextDecoder("utf-8", { fatal: false });

function concatUint8(a, b) {
  const out = new Uint8Array(a.byteLength + b.byteLength);
  out.set(a, 0);
  out.set(b, a.byteLength);
  return out;
}

export function appendLiveOutput(prev, chunk, serverTruncated) {
  const chunkBytes = utf8Encoder.encode(String(chunk || ""));
  const entry = prev || { rawBytes: new Uint8Array(0), headBytes: null, tailBytes: new Uint8Array(0), totalBytes: 0, truncated: false, text: "" };
  entry.totalBytes += chunkBytes.byteLength;
  entry.truncated = entry.truncated || Boolean(serverTruncated);
  if (!entry.headBytes) {
    const combined = concatUint8(entry.rawBytes, chunkBytes);
    if (combined.byteLength <= LIVE_LIMIT_BYTES) {
      entry.rawBytes = combined;
      entry.text = utf8Decoder.decode(combined);
      return entry;
    }
    entry.headBytes = combined.slice(0, LIVE_HEAD_BYTES);
    entry.tailBytes = combined.slice(combined.byteLength - LIVE_TAIL_BYTES);
    entry.rawBytes = new Uint8Array(0);
    entry.truncated = true;
  } else {
    const combinedTail = concatUint8(entry.tailBytes, chunkBytes);
    entry.tailBytes = combinedTail.byteLength > LIVE_TAIL_BYTES ? combinedTail.slice(combinedTail.byteLength - LIVE_TAIL_BYTES) : combinedTail;
    entry.truncated = true;
  }
  const omitted = Math.max(0, entry.totalBytes - entry.headBytes.byteLength - entry.tailBytes.byteLength);
  entry.text = `${utf8Decoder.decode(entry.headBytes)}\n… [${formatBytes(omitted)} omitted — open View Full Output] …\n${utf8Decoder.decode(entry.tailBytes)}`;
  return entry;
}
