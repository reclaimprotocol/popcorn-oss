import { expect, test } from 'bun:test';
import { createSecretVerifier } from './secret-verifier';

function setup(options: { maxEntries?: number } = {}) {
  const state = { time: 0, calls: 0, fail: false };
  const verify = createSecretVerifier({
    now: () => state.time,
    ttlMs: 60_000,
    ...options,
    compare: async (secret, hash) => {
      state.calls++;
      await Promise.resolve();
      if (state.fail) throw new Error('compare failed');
      return hash === `hash:${secret}`;
    },
  });
  return { state, verify };
}

test('reuses a successful check until it expires, without extending it', async () => {
  const { state, verify } = setup();
  expect(await verify('a', 's', 'hash:s')).toBe(true);
  state.time = 59_999;
  expect(await verify('a', 's', 'hash:s')).toBe(true);
  expect(state.calls).toBe(1);
  state.time = 60_000;
  expect(await verify('a', 's', 'hash:s')).toBe(true);
  expect(state.calls).toBe(2);
});

test('shares one comparison between simultaneous requests', async () => {
  const { state, verify } = setup();
  expect(await Promise.all(Array.from({ length: 50 }, () => verify('a', 's', 'hash:s')))).toEqual(Array(50).fill(true));
  expect(state.calls).toBe(1);
});

test('never remembers a wrong secret, and a valid entry does not admit one', async () => {
  const { state, verify } = setup();
  expect(await verify('a', 's', 'hash:s')).toBe(true);
  expect(await verify('a', 'wrong', 'hash:s')).toBe(false);
  expect(await verify('a', 'wrong', 'hash:s')).toBe(false);
  expect(state.calls).toBe(3);
});

test('checks again for another client or a changed hash', async () => {
  const { state, verify } = setup();
  await verify('a', 's', 'hash:s');
  expect(await verify('a', 's', 'hash:rotated')).toBe(false);
  expect(await verify('b', 's', 'hash:s')).toBe(true);
  expect(state.calls).toBe(3);
});

test('retries after a comparison error', async () => {
  const { state, verify } = setup();
  state.fail = true;
  await expect(verify('a', 's', 'hash:s')).rejects.toThrow('compare failed');
  state.fail = false;
  expect(await verify('a', 's', 'hash:s')).toBe(true);
});

test('drops the oldest entry at the size limit', async () => {
  const { state, verify } = setup({ maxEntries: 2 });
  for (const id of ['a', 'b', 'c']) await verify(id, 's', 'hash:s');
  await verify('c', 's', 'hash:s');
  await verify('b', 's', 'hash:s');
  expect(state.calls).toBe(3);
  await verify('a', 's', 'hash:s');
  expect(state.calls).toBe(4);
});

// A separate process, because mocking ./db would leak into the other test files.
test('the client is read on every request, so deactivation and rotation apply at once', async () => {
  const child = Bun.spawn(['bun', '-e', `
    const {mock}=await import('bun:test');
    const bcrypt=(await import('bcrypt')).default;
    let reads=0,row={id:'a',active:true,secretHash:await bcrypt.hash('s',4)};
    mock.module('./src/db',()=>({db:{select:()=>({from:()=>({where:()=>({limit:async()=>{reads++;return row?[row]:[]}})})})}}));
    const {ClientService}=await import('./src/clients.ts');
    const check=secret=>ClientService.validateCredentials('a',secret);
    const results=[await check('s'),await check('s'),await check('wrong')];
    row={...row,active:false};results.push(await check('s'));
    row={...row,active:true,secretHash:await bcrypt.hash('new',4)};results.push(await check('s'),await check('new'));
    row=null;results.push(await check('new'));
    console.log(JSON.stringify({results,reads}));
  `], { cwd: `${import.meta.dir}/..`, stdout: 'pipe', stderr: 'pipe' });
  const [code, stdout, stderr] = await Promise.all([child.exited, new Response(child.stdout).text(), new Response(child.stderr).text()]);
  expect(code, stderr).toBe(0);
  expect(JSON.parse(stdout.trim().split('\n').at(-1)!)).toEqual({ results: [true, true, false, false, false, true, false], reads: 7 });
});
