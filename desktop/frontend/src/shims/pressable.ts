// SPDX-License-Identifier: GPL-3.0-or-later

// react-native-web's Pressable, plus two things the mobile source counts on
// and react-native-web leaves out: `accessibilityState`, which it ignores (a
// screen reader could not tell which location is chosen or whether a switch is
// on), and Space, which it accepts on buttons only.
import { createElement, type KeyboardEvent, type ReactElement } from 'react';
import { Pressable as WebPressable } from 'react-native-web';

interface AccessibilityState {
  busy?: boolean;
  checked?: boolean | 'mixed';
  disabled?: boolean;
  expanded?: boolean;
  selected?: boolean;
}

interface PressableProps {
  accessibilityRole?: string;
  accessibilityState?: AccessibilityState;
  onKeyDown?: (event: KeyboardEvent<HTMLElement>) => void;
  [prop: string]: unknown;
}

const SPACE_ROLES = new Set(['checkbox', 'radio', 'switch', 'tab']);

export function Pressable({
  accessibilityState,
  onKeyDown,
  ...props
}: PressableProps): ReactElement {
  const { accessibilityRole } = props;
  return createElement(WebPressable, {
    'aria-busy': accessibilityState?.busy,
    'aria-checked': accessibilityState?.checked,
    'aria-expanded': accessibilityState?.expanded,
    'aria-selected': accessibilityState?.selected,
    ...props,
    onKeyDown: (event: KeyboardEvent<HTMLElement>) => {
      onKeyDown?.(event);
      if (
        event.key === ' ' &&
        event.target === event.currentTarget &&
        accessibilityRole != null &&
        SPACE_ROLES.has(accessibilityRole)
      ) {
        event.preventDefault(); // Space would scroll the list.
        if (!event.repeat) {
          event.currentTarget.click();
        }
      }
    },
  });
}
