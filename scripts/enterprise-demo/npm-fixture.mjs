// Minimal npm registry fixture for the enterprise demo. It serves the package
// metadata and tarballs that the launch script generated, so skill-dock imports
// real tarballs and computes real digests.
import { createServer } from 'node:http';
import { createReadStream, readFileSync, statSync } from 'node:fs';
import { join } from 'node:path';

const root = process.argv[2];
const port = Number(process.argv[3] ?? 0);
if (!root || !port) {
  console.error('usage: npm-fixture.mjs <work-dir> <port>');
  process.exit(2);
}

const metadata = JSON.parse(readFileSync(join(root, 'registry', 'metadata.json'), 'utf8'));

// Maps an npm tarball path to the packed file, accepting the leading "@" that
// npm clients send and the form the catalog writes, and nothing else.
function tarballFilePath(path) {
  const segments = path.replace(/^@/, '').split('/');
  if (segments.length < 4 || segments[segments.length - 2] !== '-') {
    return null;
  }
  const scope = segments[segments.length - 4];
  const file = segments[segments.length - 1];
  return `${scope}-${file}`;
}

const server = createServer((request, response) => {
  const path = decodeURIComponent((request.url ?? '/').split('?')[0].slice(1));

  const tarballFile = tarballFilePath(path);
  if (tarballFile !== null) {
    const file = join(root, 'registry', 'tarballs', tarballFile);
    try {
      if (!statSync(file).isFile()) throw new Error('not a file');
    } catch {
      response.writeHead(404).end();
      return;
    }
    response.writeHead(200, { 'Content-Type': 'application/octet-stream' });
    createReadStream(file).pipe(response);
    return;
  }

  if (metadata[path]) {
    response.writeHead(200, { 'Content-Type': 'application/json' });
    response.end(JSON.stringify(metadata[path]));
    return;
  }

  response.writeHead(404, { 'Content-Type': 'application/json' });
  response.end(JSON.stringify({ error: 'package not found' }));
});

server.listen(port, '127.0.0.1', () => {
  console.log(`npm fixture listening on http://127.0.0.1:${port}`);
});
