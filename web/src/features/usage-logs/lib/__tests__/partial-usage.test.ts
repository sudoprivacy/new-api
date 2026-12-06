/*
Copyright (C) 2023-2026 QuantumNous

This program is free software: you can redistribute it and/or modify
it under the terms of the GNU Affero General Public License as
published by the Free Software Foundation, either version 3 of the
License, or (at your option) any later version.

This program is distributed in the hope that it will be useful,
but WITHOUT ANY WARRANTY; without even the implied warranty of
MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
GNU Affero General Public License for more details.

You should have received a copy of the GNU Affero General Public License
along with this program. If not, see <https://www.gnu.org/licenses/>.

For commercial licensing, please contact support@quantumnous.com
*/
import { expect, test } from 'vitest'

import { parseLogOther, partialUsageLabel } from '../format'

test('receipt labels are available to the owner without internal debug data', () => {
  expect(partialUsageLabel(parseLogOther('{"usage_partial":true}'))).toBe(
    'Partial usage (upstream counters)'
  )
  expect(partialUsageLabel(parseLogOther('{"usage_partial":true,"usage_estimated":true}'))).toBe(
    'Partial usage (estimated)'
  )
})

test('older records and complete receipts do not infer a label from the transport diagnostics', () => {
  expect(partialUsageLabel(null)).toBeNull()
  expect(partialUsageLabel(parseLogOther('{"stream_status":{"status":"error"}}'))).toBeNull()
  expect(partialUsageLabel(parseLogOther('{"usage_partial":false}'))).toBeNull()
})
