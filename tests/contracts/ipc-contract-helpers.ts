import ts from 'typescript'

export interface GoReport {
  methods: { name: string; arity: number; file: string; line: number }[]
  consts: { name: string; value: string; file: string; line: number }[]
  structs: {
    packageName: string
    name: string
    file: string
    line: number
    fields: { goName: string; jsonName: string; optional: boolean }[]
  }[]
  knownCodes: string[]
}
export interface TsInspection {
  /** interface fields mapped to whether they are optional */
  interfaces: Map<string, Map<string, boolean>>
  stringUnions: Map<string, string[]>
  ipc: Map<string, string>
  bindings: { name: string; arity: number; line: number }[]
  dynamicBindingCalls: { line: number; text: string }[]
  eventSubscriptions: { key: string; line: number }[]
  sshCodes: string[]
}

function unwrap(expression: ts.Expression): ts.Expression {
  let current = expression
  while (
    ts.isAsExpression(current) ||
    ts.isSatisfiesExpression(current) ||
    ts.isParenthesizedExpression(current)
  ) {
    current = current.expression
  }
  return current
}

function nameText(name: ts.PropertyName, source: ts.SourceFile): string {
  return ts.isIdentifier(name) || ts.isStringLiteral(name) || ts.isNumericLiteral(name)
    ? name.text
    : name.getText(source)
}

export function inspectTs(fileName: string, text: string): TsInspection {
  const source = ts.createSourceFile(fileName, text, ts.ScriptTarget.Latest, true, ts.ScriptKind.TS)
  const result: TsInspection = {
    interfaces: new Map(),
    stringUnions: new Map(),
    ipc: new Map(),
    bindings: [],
    dynamicBindingCalls: [],
    eventSubscriptions: [],
    sshCodes: []
  }
  const lineOf = (node: ts.Node): number =>
    source.getLineAndCharacterOfPosition(node.getStart(source)).line + 1

  for (const statement of source.statements) {
    if (ts.isInterfaceDeclaration(statement)) {
      const fields = new Map<string, boolean>()
      for (const member of statement.members) {
        if (ts.isPropertySignature(member)) {
          fields.set(nameText(member.name, source), member.questionToken !== undefined)
        }
      }
      result.interfaces.set(statement.name.text, fields)
    } else if (ts.isTypeAliasDeclaration(statement) && ts.isUnionTypeNode(statement.type)) {
      const values: string[] = []
      for (const member of statement.type.types) {
        if (!ts.isLiteralTypeNode(member) || !ts.isStringLiteral(member.literal)) {
          values.length = 0
          break
        }
        values.push(member.literal.text)
      }
      if (values.length > 0) result.stringUnions.set(statement.name.text, values)
    } else if (ts.isVariableStatement(statement)) {
      for (const declaration of statement.declarationList.declarations) {
        if (!ts.isIdentifier(declaration.name) || !declaration.initializer) continue
        let initializer = unwrap(declaration.initializer)
        if (declaration.name.text === 'IPC' && ts.isObjectLiteralExpression(initializer)) {
          for (const property of initializer.properties) {
            if (!ts.isPropertyAssignment(property)) continue
            const value = unwrap(property.initializer)
            if (ts.isStringLiteral(value))
              result.ipc.set(nameText(property.name, source), value.text)
          }
        }
        if (declaration.name.text === 'SSH_CODES') {
          if (ts.isNewExpression(initializer) && initializer.arguments?.length) {
            initializer = unwrap(initializer.arguments[0])
          }
          if (ts.isArrayLiteralExpression(initializer)) {
            for (const element of initializer.elements) {
              const value = unwrap(element)
              if (ts.isStringLiteral(value)) result.sshCodes.push(value.text)
            }
          }
        }
      }
    }
  }

  const visit = (node: ts.Node): void => {
    if (ts.isCallExpression(node) && ts.isPropertyAccessExpression(node.expression)) {
      const callee = node.expression
      const owner = callee.expression
      if (ts.isIdentifier(owner) && owner.text === 'bridge' && callee.name.text === 'call') {
        const [methodArg, ...rest] = node.arguments
        if (methodArg && ts.isStringLiteral(methodArg)) {
          result.bindings.push({ name: methodArg.text, arity: rest.length, line: lineOf(node) })
        } else {
          result.dynamicBindingCalls.push({ line: lineOf(node), text: node.getText(source) })
        }
      }
      if (ts.isIdentifier(owner) && owner.text === 'events' && callee.name.text === 'on') {
        const eventArg = node.arguments[0]
        if (eventArg && ts.isPropertyAccessExpression(eventArg)) {
          result.eventSubscriptions.push({
            key: nameText(eventArg.name, source),
            line: lineOf(node)
          })
        }
      }
    }
    ts.forEachChild(node, visit)
  }
  visit(source)
  return result
}
