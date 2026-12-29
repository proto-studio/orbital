// process.stdin, a Readable over the runtime's stdin. Like Node's getStdin
// (lib/internal/bootstrap/switches/is_main_thread.js), it's made when a script first asks for
// it, reads nothing until something wants data, and keeps the program running only while it
// reads.
//
// native.read(size, callback) reads once off the JavaScript thread and calls back with
// ([errno, code], null) or (null, base64), empty at the end of the input. While a read is
// under way another only holds the program open for it again. native.hold(held) says whether
// the read under way does that.
(function (native, isTTY) {
  'use strict';

  function makeStdin() {
    const streams = globalThis.__stream_module;
    // An embedder can register process without the stream and buffer modules.
    if (!streams || typeof Buffer !== 'function') {
      return Object.assign(typeof EventEmitter === 'function' ? new EventEmitter() : {}, {
        readable: true,
        resume() { return this; },
        pause() { return this; },
        setEncoding() { return this; },
        read() { return null; }
      });
    }

    let referenced = true;
    // Set while a paused stdin wants nothing. What the read then under way gets is kept in
    // late until something wants data again, as it would wait in the pipe for Node.
    let stopped = false;
    let late = null;
    const stdin = new streams.Readable({
      highWaterMark: 65536,
      read(size) {
        stopped = false;
        if (late) {
          const [failure, data] = late;
          late = null;
          onread(failure, data);
          return;
        }
        native.read(size, onread);
        native.hold(referenced);
      },
      destroy(err, callback) {
        native.hold(false);
        callback(err);
      }
    });
    function onread(failure, data) {
      if (stdin.destroyed) return;
      if (stopped) {
        late = [failure, data];
        return;
      }
      if (failure) {
        const err = new Error('read ' + failure[1]);
        err.errno = failure[0];
        err.code = failure[1];
        err.syscall = 'read';
        stdin.destroy(err);
      } else {
        stdin.push(data === '' ? null : Buffer.from(data, 'base64'));
      }
    }
    // A paused stdin stops reading, so the program can end.
    stdin.on('pause', () => process.nextTick(() => {
      if (stdin.readableFlowing) return;
      stdin._readableState.reading = false;
      stopped = true;
      native.hold(false);
    }));
    stdin.ref = function () {
      referenced = true;
      native.hold(stdin._readableState.reading);
      return this;
    };
    stdin.unref = function () {
      referenced = false;
      native.hold(false);
      return this;
    };
    return stdin;
  }

  let stdin;
  Object.defineProperty(process, 'stdin', {
    configurable: true,
    enumerable: true,
    get() {
      if (!stdin) {
        stdin = makeStdin();
        stdin.fd = 0;
        stdin.isTTY = isTTY;
        stdin.writable = false;
      }
      return stdin;
    }
  });
})
