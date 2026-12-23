// sudoapi: Claude SDK channel compatibility.

import { expect, test } from 'vitest'

import { CHANNEL_TYPE_CLAUDE_SDK, CHANNEL_TYPE_OPTIONS } from '../../constants'
import {
  CHANNEL_FORM_DEFAULT_VALUES,
  channelFormSchema,
  transformFormDataToCreatePayload,
} from '../channel-form'

test('Claude SDK requires an upstream and saves Claude request settings', () => {
  expect(CHANNEL_TYPE_OPTIONS).toContainEqual({
    value: CHANNEL_TYPE_CLAUDE_SDK,
    label: 'Claude SDK',
  })
  const values = {
    ...CHANNEL_FORM_DEFAULT_VALUES,
    type: CHANNEL_TYPE_CLAUDE_SDK,
    name: 'SDK upstream',
    key: 'fixture',
    models: 'claude-sonnet-4-6',
    claude_beta_query: true,
    allow_speed: true,
    allow_inference_geo: true,
  }
  expect(
    channelFormSchema.safeParse({ ...values, base_url: ' ' }).success
  ).toBe(false)
  const form = channelFormSchema.parse({
    ...values,
    base_url: 'https://sdk.example/',
  })
  const { channel } = transformFormDataToCreatePayload(form)
  expect(channel.type).toBe(CHANNEL_TYPE_CLAUDE_SDK)
  expect(channel.base_url).toBe('https://sdk.example')
  expect(JSON.parse(channel.settings ?? '{}')).toMatchObject({
    claude_beta_query: true,
    allow_speed: true,
    allow_inference_geo: true,
  })
})
