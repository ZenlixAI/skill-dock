// Builds the demo registry metadata, the enterprise fixture, and the public key
// map from the tarballs the launch script packed.
import { readFileSync, writeFileSync } from 'node:fs';
import { join } from 'node:path';

const work = process.argv[2];
const npmPort = Number(process.argv[3]);
const keyId = process.argv[4];
if (!work || !npmPort || !keyId) {
  console.error('usage: prepare-fixture.mjs <work-dir> <npm-port> <key-id>');
  process.exit(2);
}

// package \t version \t tarball-file \t integrity \t shasum \t manifest-digest
const releases = readFileSync(join(work, 'releases.tsv'), 'utf8')
  .split('\n')
  .filter(Boolean)
  .map((line) => {
    const [packageName, version, file, integrity, shasum, manifestDigest] = line.split('\t');
    if (!packageName || !version || !file || !integrity || !shasum || !manifestDigest) {
      throw new Error(`malformed release line: ${line}`);
    }
    return { packageName, version, file, integrity, shasum, manifestDigest };
  });

const byPackage = new Map();
for (const release of releases) {
  const list = byPackage.get(release.packageName) ?? [];
  list.push(release);
  byPackage.set(release.packageName, list);
}

const tarballBase = `http://127.0.0.1:${npmPort}`;

// The fixture speaks the npm registry layout the catalog publishes and the
// skills CLI requests: /@scope/name/-/name-version.tgz.
const npmTarballURL = (packageName, version) => {
  const [scope, name] = packageName.replace(/^@/, '').split('/');
  return `${tarballBase}/@${scope}/${name}/-/${name}-${version}.tgz`;
};
const publishedAt = '2026-12-01T00:00:00.000Z';

const metadata = Object.fromEntries(
  [...byPackage].map(([packageName, list]) => [
    packageName,
    {
      name: packageName,
      description: 'Demo skill for the enterprise skill-center acceptance story',
      'dist-tags': { latest: list[list.length - 1].version },
      time: Object.fromEntries(list.map((release) => [release.version, publishedAt])),
      versions: Object.fromEntries(
        list.map((release) => [
          release.version,
          {
            name: packageName,
            version: release.version,
            description: 'Demo skill for the enterprise skill-center acceptance story',
            skill: { displayName: 'Enterprise demo skill' },
            dist: {
              tarball: npmTarballURL(release.packageName, release.version),
              integrity: release.integrity,
              shasum: release.shasum,
            },
          },
        ]),
      ),
    },
  ]),
);

const fixture = {
  orgId: 'org-demo',
  tenants: [{ tenantId: 'tenant-a' }, { tenantId: 'tenant-b' }],
  principals: [
    {
      token: 'demo-admin-a',
      tenantId: 'tenant-a',
      subjectId: 'admin-a',
      subjectType: 'user',
      roles: ['admin', 'publisher'],
      scopes: ['skill:consume', 'skill:report', 'skill:approve'],
    },
    {
      token: 'demo-member-a',
      tenantId: 'tenant-a',
      subjectId: 'member-a',
      subjectType: 'user',
      roles: ['member'],
      scopes: ['skill:consume', 'skill:report'],
    },
    {
      token: 'demo-admin-b',
      tenantId: 'tenant-b',
      subjectId: 'admin-b',
      subjectType: 'user',
      roles: ['admin', 'publisher'],
      scopes: ['skill:consume', 'skill:report', 'skill:approve'],
    },
    {
      token: 'demo-member-b',
      tenantId: 'tenant-b',
      subjectId: 'member-b',
      subjectType: 'user',
      roles: ['member'],
      scopes: ['skill:consume', 'skill:report'],
    },
  ],
  packages: [...byPackage.keys()].map((packageName) => ({ packageName, tenantId: 'tenant-a' })),
  approvals: releases.map((release) => ({
    packageName: release.packageName,
    version: release.version,
    integrity: release.manifestDigest,
  })),
  catalog: releases.map((release) => ({ packageName: release.packageName, version: release.version })),
};

const keys = { [keyId]: readFileSync(join(work, 'keys', 'public.pem'), 'utf8') };

writeFileSync(join(work, 'registry', 'metadata.json'), JSON.stringify(metadata, null, 2));
writeFileSync(join(work, 'fixture.json'), JSON.stringify(fixture, null, 2));
writeFileSync(join(work, 'keys', 'keys.json'), JSON.stringify(keys, null, 2));
console.log(JSON.stringify({ releases: releases.map((release) => ({ version: release.version, manifestDigest: release.manifestDigest })) }));
