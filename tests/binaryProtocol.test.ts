import fs from 'fs';
import path from 'path';
import {
  BIN_MSG_TYPE,
  encodeBinaryPacket,
  decodeBinaryPacket,
  encodeBinaryJsonBufferPacket,
  decodeBinaryJsonBufferPacket,
  encodeControlJsonPacket,
  decodeControlJsonPacket,
} from '../src/shared/protocol/binaryProtocol';

describe('binaryProtocol', () => {
  it('encodes and decodes binary packets correctly with Buffer payload', () => {
    const rawPayload = Buffer.from('hello raw binary stdout\n', 'utf-8');
    const encoded = encodeBinaryPacket(BIN_MSG_TYPE.STREAM_OUTPUT, 'task-xyz-123', rawPayload);

    expect(Buffer.isBuffer(encoded)).toBe(true);
    expect(encoded[0]).toBe(BIN_MSG_TYPE.STREAM_OUTPUT);
    expect(encoded[1]).toBe('task-xyz-123'.length);

    const decoded = decodeBinaryPacket(encoded);
    expect(decoded).not.toBeNull();
    expect(decoded!.msgType).toBe(BIN_MSG_TYPE.STREAM_OUTPUT);
    expect(decoded!.id).toBe('task-xyz-123');
    expect(decoded!.payload.toString('utf-8')).toBe('hello raw binary stdout\n');
  });

  it('handles arbitrary binary bytes (including zero bytes)', () => {
    const rawBytes = Buffer.from([0x00, 0xff, 0x1b, 0x5b, 0x32, 0x4a, 0x00]);
    const encoded = encodeBinaryPacket(BIN_MSG_TYPE.STREAM_INPUT, 'exec-1', rawBytes);

    const decoded = decodeBinaryPacket(encoded);
    expect(decoded).not.toBeNull();
    expect(decoded!.payload).toEqual(rawBytes);
  });

  it('returns null for corrupted or undersized buffers', () => {
    expect(decodeBinaryPacket(Buffer.alloc(0))).toBeNull();
    expect(decodeBinaryPacket(Buffer.from([0x01]))).toBeNull();

    // IdLen declared as 10, but buffer only has 5 bytes
    const truncated = Buffer.from([0x01, 10, 0x61, 0x62, 0x63]);
    expect(decodeBinaryPacket(truncated)).toBeNull();
  });
});

describe('shared protocol vectors', () => {
  const vectorsPath = path.join(__dirname, '..', 'testdata', 'protocol_vectors.json');
  const vectors = JSON.parse(fs.readFileSync(vectorsPath, 'utf-8'));

  it('matches binary_packet vector byte-for-byte', () => {
    const v = vectors.binary_packet;
    const expected = Buffer.from(v.expectedHex, 'hex');
    const encoded = encodeBinaryPacket(v.msgType, v.id, Buffer.from(v.payloadUtf8, 'utf-8'));
    expect(encoded).toEqual(expected);

    const decoded = decodeBinaryPacket(expected);
    expect(decoded).not.toBeNull();
    expect(decoded!.msgType).toBe(v.msgType);
    expect(decoded!.id).toBe(v.id);
    expect(decoded!.payload.toString('utf-8')).toBe(v.payloadUtf8);
  });

  it('matches binary_packet_raw vector byte-for-byte', () => {
    const v = vectors.binary_packet_raw;
    const expected = Buffer.from(v.expectedHex, 'hex');
    const rawPayload = Buffer.from(v.payloadHex, 'hex');
    const encoded = encodeBinaryPacket(v.msgType, v.id, rawPayload);
    expect(encoded).toEqual(expected);

    const decoded = decodeBinaryPacket(expected);
    expect(decoded).not.toBeNull();
    expect(decoded!.msgType).toBe(v.msgType);
    expect(decoded!.id).toBe(v.id);
    expect(decoded!.payload).toEqual(rawPayload);
  });

  it('matches file_chunk_res vector byte-for-byte', () => {
    const v = vectors.file_chunk_res;
    const expected = Buffer.from(v.expectedHex, 'hex');
    const rawData = Buffer.from(v.rawDataHex, 'hex');
    const encoded = encodeBinaryJsonBufferPacket(v.msgType, v.id, v.meta, rawData);
    expect(encoded).toEqual(expected);

    const decoded = decodeBinaryJsonBufferPacket(expected);
    expect(decoded).not.toBeNull();
    expect(decoded!.msgType).toBe(v.msgType);
    expect(decoded!.id).toBe(v.id);
    expect(decoded!.meta).toEqual(v.meta);
    expect(decoded!.rawData).toEqual(rawData);
  });

  it('matches control_json vector byte-for-byte', () => {
    const v = vectors.control_json;
    const expected = Buffer.from(v.expectedHex, 'hex');
    const encoded = encodeControlJsonPacket(v.control, v.id);
    expect(encoded).toEqual(expected);

    const decoded = decodeControlJsonPacket(expected);
    expect(decoded).not.toBeNull();
    expect(decoded).toEqual(v.control);
  });
});
