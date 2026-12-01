import { jsHostDriver } from './js-host.mjs'

export { dshForPreviousArchive, EnvironmentError, installedVersions, openBrowser, redact, until } from './js-host.mjs'

/**
 * @typedef {object} HostContext
 * @property {string} scratch Directory for disposable hosts and install templates.
 * @property {object} browser Playwright browser.
 * @property {string} reportDir Directory for this scenario attempt's evidence.
 * @property {function(string, object): void} note Evidence callback.
 * @property {object} [trace] Per-host transport recorder.
 */

/**
 * @typedef {object} Host
 * @property {string} root
 * @property {string} home Isolated data directory.
 * @property {string} bin Controlled fixture executable directory.
 * @property {string} workspace Isolated working directory.
 * @property {string} url Authenticated browser origin.
 * @property {object} page Playwright page.
 * @property {object} model Fixture model with calls and a configurable reply callback.
 * @property {function(object, string=): Promise<void>} install
 * @property {function(object=): Promise<void>} start
 * @property {function(string=): Promise<void>} stop
 * @property {function(): Promise<void>} restart
 * @property {function(): Promise<void>} close
 * @property {function(string, object=, object=): Promise<object>} rpc
 * @property {function(string, object=): Promise<*>} bot
 * @property {function(): Promise<object>} snapshot
 * @property {function(string, object, object=): Promise<object>} post Authenticated JSON route.
 * @property {function(string, object=): Promise<Response>} fetch Other HTTP boundaries driven by a case.
 * @property {function(string): Promise<void>} capture
 * @property {function(): string} diagnostics
 */

/**
 * @typedef {{ createHost(context: HostContext, options?: object): Promise<Host> }} HostDriver
 */

/**
 * @param {HostContext} context
 * @param {object} [options]
 * @param {HostDriver} [driver]
 * @returns {Promise<Host>}
 */
export function createHost(context, options, driver = jsHostDriver) {
  return driver.createHost(context, options)
}
