// Prints how UTF-8 decodes, as JSON: malformed input byte by byte, and every kind of view of
// the bytes, through TextDecoder, Buffer.toString, Response and Request.
const { createHash } = require('crypto');
const report = typeof done === 'function' ? done : (v) => console.log(JSON.stringify(v));

// Escaped, so that a lone surrogate or U+FFFD can be read in a diff.
const show = (s) => s.replace(/[^\x20-\x7e]/g, (c) => '\\u' + c.charCodeAt(0).toString(16).padStart(4, '0'));
const attempt = (f) => { try { return show(f()); } catch (e) { return `${e.name} ${e.code}`; } };

const sequences = {
  'ascii': '6869',
  'two bytes': 'c3a9',
  'three bytes': 'e282ac',
  'four bytes': 'f09f9880',
  'highest code point': 'f48fbfbf',
  'nul': '610062',
  'lone continuation': '80',
  'run of continuations': '61808182bf62',
  'two bytes cut off': '61c3',
  'three bytes cut off after 1': '61e2',
  'three bytes cut off after 2': '61e282',
  'four bytes cut off after 1': '61f0',
  'four bytes cut off after 2': '61f09f',
  'four bytes cut off after 3': '61f09f98',
  'cut off by ascii': 'e28241f09f9842c343',
  'cut off by another lead': 'e282e282acf09ff09f9880',
  'high surrogate': 'eda080',
  'low surrogate': 'edb080',
  'surrogate pair': 'eda0bdedb880',
  'surrogate cut off': '61eda0',
  'last before surrogates': 'ed9fbf',
  'first after surrogates': 'ee8080',
  'overlong 2': 'c080c1bf',
  'overlong 3': 'e08080e09fbf',
  'overlong 4': 'f0808080f08fbfbf',
  'past the last code point': 'f4908080',
  'invalid leads': 'f5f6f7f8fbfcfdfeff',
  'noncharacters': 'efbfbeefbfbfefb790',
};

const out = { malformed: {}, long: {}, views: {}, bodies: {} };
for (const [name, hex] of Object.entries(sequences)) {
  const bytes = Buffer.from(hex, 'hex');
  out.malformed[name] = {
    toString: show(bytes.toString('utf8')),
    decode: show(new TextDecoder().decode(bytes)),
  };
  // Long enough that the bytes and the string aren't stored the way short ones are, with the
  // sequence at the very end.
  const long = Buffer.concat([Buffer.from('é'.repeat(100)), bytes]);
  out.long[name] = {
    toString: show(long.toString('utf8').slice(100)),
    decode: show(new TextDecoder().decode(long).slice(100)),
  };
}

// Every sequence of up to three of the bytes where the rules change, hashed.
const edges = [0x41, 0x7f, 0x80, 0x8f, 0x90, 0x9f, 0xa0, 0xbf, 0xc0, 0xc1, 0xc2, 0xdf, 0xe0, 0xe1,
  0xec, 0xed, 0xee, 0xef, 0xf0, 0xf1, 0xf3, 0xf4, 0xf5, 0xff];
for (const how of ['toString', 'decode']) {
  const hash = createHash('sha256');
  const decoder = new TextDecoder();
  let batch = [];
  const add = (...bytes) => {
    const buf = Buffer.from(bytes);
    batch.push(show(how === 'toString' ? buf.toString() : decoder.decode(buf)));
    if (batch.length === 1000) { hash.update(batch.join('|')); batch = []; }
  };
  for (const a of edges) {
    add(a);
    for (const b of edges) {
      add(a, b);
      for (const c of edges) {
        add(a, b, c);
        add(0xf0, a, b, c);
        add(0xf4, a, b, c);
      }
    }
  }
  hash.update(batch.join('|'));
  out[how + ' of every edge'] = hash.digest('hex');
}

// "héllo wörld" with other text around it, so reading outside the view shows.
for (const pad of [8, 200]) {
  const text = Buffer.from('héllo wörld!');
  const { buffer } = new Uint8Array([...Buffer.alloc(pad, 'a'), ...text, ...Buffer.alloc(pad, 'z')]);
  const n = text.length; // 14
  const shared = new SharedArrayBuffer(n);
  new Uint8Array(shared).set(text);
  const views = {
    ArrayBuffer: buffer.slice(pad, pad + n),
    SharedArrayBuffer: shared,
    'Uint8Array of a SharedArrayBuffer': new Uint8Array(shared, 7),
    Uint8Array: new Uint8Array(buffer, pad, n),
    Uint8ClampedArray: new Uint8ClampedArray(buffer, pad, n),
    Int8Array: new Int8Array(buffer, pad, n),
    Uint16Array: new Uint16Array(buffer, pad, n / 2),
    Float32Array: new Float32Array(buffer, pad, 3),
    BigInt64Array: new BigInt64Array(buffer, pad, 1),
    DataView: new DataView(buffer, pad, n),
    'DataView to the end': new DataView(buffer, pad),
    'DataView within a character': new DataView(buffer, pad + 2, 6),
    Buffer: Buffer.from(buffer, pad, n),
    subarray: new Uint8Array(buffer).subarray(pad + 1, pad + 7),
    empty: new Uint8Array(buffer, pad, 0),
    'empty ArrayBuffer': new ArrayBuffer(0),
  };
  const seen = (out.views[pad] = {});
  for (const [name, view] of Object.entries(views)) {
    seen[name] = attempt(() => new TextDecoder().decode(view));
  }
  const buf = Buffer.from(buffer, pad, n);
  seen['toString range'] = attempt(() => buf.toString('utf8', 2, 9));
  seen['toString past the end'] = attempt(() => buf.toString('utf8', 9, 100));
}
out.views.nothing = attempt(() => new TextDecoder().decode());
out.views.undefined = attempt(() => new TextDecoder().decode(undefined));
out.views.string = attempt(() => new TextDecoder().decode('text'));
out.views.number = attempt(() => new TextDecoder().decode(5));

(async () => {
  const json = Buffer.from('..{"k":"é€😀"}..');
  const part = new Uint8Array(json.buffer, json.byteOffset + 2, json.length - 4);
  const broken = Buffer.from('61e28262eda080f09f98', 'hex');
  for (const [name, make] of Object.entries({
    Response: (body) => new Response(body),
    Request: (body) => new Request('http://example.test/', { method: 'POST', body }),
  })) {
    out.bodies[name] = {
      text: show(await make(part).text()),
      json: show((await make(part).json()).k),
      dataView: show(await make(new DataView(part.buffer, part.byteOffset, part.byteLength)).text()),
      arrayBuffer: show(await make(part.slice().buffer).text()),
      malformed: show(await make(broken).text()),
    };
  }
  report(out);
})();
