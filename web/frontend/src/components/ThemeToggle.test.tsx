// @vitest-environment jsdom
import { cleanup, render, screen } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, beforeEach, describe, expect, it } from 'vitest';
import { ThemeToggle } from './ThemeToggle';

beforeEach(() => {
  localStorage.clear();
  delete document.documentElement.dataset.theme;
});

afterEach(cleanup);

describe('ThemeToggle', () => {
  it('cycles system, light, dark and back, persisting the choice', async () => {
    render(<ThemeToggle />);
    const button = () => screen.getByRole('button');
    expect(button().getAttribute('aria-label')).toBe('Switch theme, currently System');

    await userEvent.click(button());
    expect(button().getAttribute('aria-label')).toBe('Switch theme, currently Light');
    expect(document.documentElement.dataset.theme).toBe('light');
    expect(localStorage.getItem('theme')).toBe('light');

    await userEvent.click(button());
    expect(button().getAttribute('title')).toBe('Theme: Dark (click to change)');
    expect(document.documentElement.dataset.theme).toBe('dark');
    expect(localStorage.getItem('theme')).toBe('dark');

    await userEvent.click(button());
    expect(button().getAttribute('aria-label')).toBe('Switch theme, currently System');
    expect(document.documentElement.dataset.theme).toBeUndefined();
    expect(localStorage.getItem('theme')).toBeNull();
  });

  it('starts from the stored theme', () => {
    localStorage.setItem('theme', 'dark');
    render(<ThemeToggle />);
    expect(screen.getByRole('button').getAttribute('aria-label')).toBe('Switch theme, currently Dark');
    expect(document.documentElement.dataset.theme).toBe('dark');
  });
});
