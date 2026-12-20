import { describe, expect, it } from 'vitest'
import {
  formatReasoningEffort,
  formatReasoningEffortMapping,
  reasoningEffortValuesEqual,
} from '@/utils/format'

describe('formatReasoningEffort', () => {
  it('title-cases known effort values', () => {
    expect(formatReasoningEffort('max')).toBe('Max')
    expect(formatReasoningEffort('x-high')).toBe('XHigh')
    expect(formatReasoningEffort('minimal')).toBe('Minimal')
    expect(formatReasoningEffort('none')).toBe('None')
    expect(formatReasoningEffort('')).toBe('-')
    expect(formatReasoningEffort('   ')).toBe('-')
    expect(formatReasoningEffort(null)).toBe('-')
    expect(formatReasoningEffort(undefined)).toBe('-')
  })
})

describe('formatReasoningEffortMapping', () => {
  it('shows a single value when requested and forwarded match', () => {
    expect(formatReasoningEffortMapping('max', 'max')).toBe('Max')
    expect(formatReasoningEffortMapping(null, 'high')).toBe('High')
  })

  it('shows requested then forwarded when mapping changed the value', () => {
    expect(formatReasoningEffortMapping('minimal', 'low')).toBe('Minimal → Low')
    expect(formatReasoningEffortMapping('none', 'low')).toBe('None → Low')
    expect(formatReasoningEffortMapping('minimal', 'minimal')).toBe('Minimal')
    expect(formatReasoningEffortMapping(null, null)).toBe('-')
    expect(formatReasoningEffortMapping('max', 'xhigh')).toBe('Max → XHigh')
    expect(formatReasoningEffortMapping('high', 'medium')).toBe('High → Medium')
  })
})

describe('reasoningEffortValuesEqual', () => {
  it('treats x-high aliases as equal', () => {
    expect(reasoningEffortValuesEqual('x-high', 'xhigh')).toBe(true)
    expect(reasoningEffortValuesEqual('max', 'xhigh')).toBe(false)
  })
})
