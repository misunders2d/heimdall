// Root-owned launcher: no owner wrapper, config, refresh token or extension discovery.
import { createRequire } from 'node:module';
import { join } from 'node:path';
import { pathToFileURL } from 'node:url';
const root = '/opt/assistant';
const packageDir = root + '/runtime/pi';
if (process.getuid() === 0 || process.env.PI_RESTRICTED_EXTERNAL_USER !== '1' || process.env.MEMENTO_PROCESSING !== '1') throw new Error('Restricted employee context required');
const agentDir = process.env.PI_CODING_AGENT_DIR;
if (!agentDir?.startsWith(process.env.HOME + '/.pi/turn-agents/')) throw new Error('Employee agent route denied');
const require = createRequire(join(packageDir, 'package.json'));
const { createJiti } = require('jiti');
const alias = Object.fromEntries(['pi-coding-agent','pi-ai','pi-tui'].map(name => ['@earendil-works/' + name, name === 'pi-coding-agent' ? join(packageDir,'dist/index.js') : join(packageDir,'node_modules/@earendil-works',name,'dist/index.js')]));
const jiti = createJiti(import.meta.url, { tryNative: false, alias });
const privileged = (await jiti.import(root + '/pi/extensions/privileged-tool-guard.ts')).default;
const lifecycle = (await jiti.import(root + '/pi/extensions/admin-lifecycle-guard.ts')).default;
const guard = (await jiti.import(root + '/heimdall/employee-guard.ts')).default;
// Pi loads only the built-in MCP from the disposable agent directory. The
// guard admits tools from its single server while retaining confined reads.
const factories = [{name:'employee-boundary',factory:async pi => {
  const [server] = JSON.parse(process.env.HEIMDALL_EMPLOYEE_MCP || '[]');
  const authorized = event => {
    if (server !== 'mellanni') return false;
    const tool = pi.getAllTools().find(t => t.name === event.toolName);
    if (tool?.sourceInfo?.path !== 'builtin:mcp') return false;
    if (['list_mcp_resources','list_mcp_resource_templates','read_mcp_resource'].includes(event.toolName)) {
      return !event.input?.server || event.input.server === server;
    }
    return tool.namespace?.name === 'mcp__mellanni';
  };
  privileged({...pi,on(event,handler) { pi.on(event,event==='tool_call' ? async (e,c) => authorized(e) ? undefined : handler(e,c) : handler); }});
  lifecycle(pi);
  guard(pi, authorized);
}}];
// Pi reports extension-load errors and can otherwise continue. Employee launches
// must fail closed if any required native factory/guard cannot initialize.
for (const entry of factories) {
  const factory = entry.factory;
  entry.factory = async (...args) => {
    try { return await factory(...args); }
    catch { process.stderr.write('Employee safety extension failed to initialize\n'); process.exit(1); }
  };
}
const args = process.argv.slice(2);
const { main } = await import(pathToFileURL(join(packageDir,'dist/main.js')).href);
await main(args, {extensionFactories: factories});
