import { leftPad, PAD } from 'left-pad'
import { leftPad as wrapped } from 'wrap'

export function direct(s: string): string {
  return leftPad(s, 4) + PAD
}

export function through(s: string): string {
  return wrapped(s, 2)
}
