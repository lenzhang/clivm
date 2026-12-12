// Use the ArkTS-aware TypeScript fork and ArkUI transforms shipped with ets-loader.
// The app has one ability and one page, each importing only platform modules.
const fs = require('node:fs')
const path = require('node:path')
const loader = process.argv[2]
const ts = require(loader + '/node_modules/typescript')
const main = require(loader + '/main')
const preprocess = require(loader + '/lib/pre_process')
const ui = require(loader + '/lib/process_ui_syntax')
const { CurrentProcessFile } = require(loader + '/lib/utils')
const { app, module: entry } = require('./module.json')
const { src: pages } = require('./resources/base/profile/main_pages.json')

const root = path.join(__dirname, 'ets')
Object.assign(main.projectConfig, {
  projectPath: root, projectRootPath: __dirname, cachePath: process.cwd(),
  moduleName: entry.name, bundleName: app.bundleName, minAPIVersion: app.minAPIVersion,
  compileMode: entry.compileMode, modulePathMap: { [entry.name]: __dirname }
})
main.partialUpdateConfig.partialUpdateMode = true
main.readAppResource(path.resolve('ResourceTable.txt'))
const options = ts.readConfigFile(loader + '/tsconfig.json', ts.sys.readFile).config.compilerOptions
options.module = 'es2020'
options.target = 'es2020'
options.sourceMap = false

// The Ark runtime resolves SDK imports by their @ohos: module record names.
function platformImports(context) {
  return source => ts.visitEachChild(source, node => {
    if (!ts.isImportDeclaration(node)) return node
    const name = node.moduleSpecifier.text
    if (!name.startsWith('@ohos.')) throw Error('Unsupported dependency ' + name)
    const specifier = ts.factory.createStringLiteral(name.replace(/^@ohos\./, '@ohos:'))
    return ts.factory.updateImportDeclaration(node, node.modifiers, node.importClause, specifier, node.assertClause)
  }, context)
}

const records = []
const abilities = entry.abilities.map(a => a.srcEntry.replace(/^\.\/ets\//, '').replace(/\.ets$/, ''))
for (const name of [...abilities, ...pages]) {
  const file = path.join(root, name + '.ets')
  CurrentProcessFile.setIsProcessingFileETS(file)
  const ctx = {
    resourcePath: file, resourceQuery: pages.includes(name) ? '?entry' : '',
    emitError(message) { throw Error(message) }, emitWarning: console.warn
  }
  const source = preprocess.call(ctx, fs.readFileSync(file, 'utf8'))
  const result = ts.transpileModule(source, {
    fileName: file, compilerOptions: options, reportDiagnostics: true,
    transformers: {
      before: [ui.processUISyntax(null, false, undefined, file, null, {})],
      after: [platformImports]
    }
  })
  for (const d of result.diagnostics) {
    console.error(file, ts.flattenDiagnosticMessageText(d.messageText, '\n'))
    if (d.category === ts.DiagnosticCategory.Error) process.exitCode = 1
  }
  for (const issue of ui.transformLog.errors) {
    console.error(file, issue)
    if (issue.type !== 'WARN') process.exitCode = 1
  }
  ui.resetLog()
  const output = path.resolve(name + '.js')
  fs.mkdirSync(path.dirname(output), { recursive: true })
  fs.writeFileSync(output, result.outputText)
  const record = app.bundleName + '/' + entry.name + '/ets/' + name
  const sourcePath = entry.name + '/src/main/ets/' + name + '.ets'
  records.push([output, record, 'esm', sourcePath, entry.name, 'false'].join(';'))
}
fs.writeFileSync('files.txt', records.join('\n') + '\n')
