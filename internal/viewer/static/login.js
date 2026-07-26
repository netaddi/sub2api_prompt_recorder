"use strict";

const parameters = new URLSearchParams(window.location.search);
const form = document.querySelector("#login-form");
const usernameInput = document.querySelector("#login-username");
const passwordInput = document.querySelector("#login-password");
const showPasswordInput = document.querySelector("#show-password");
const errorMessage = document.querySelector("#login-error");
const submitButton = form.querySelector(".login-submit");

if (parameters.get("error") === "1") {
  errorMessage.hidden = false;
} else if (parameters.get("error") === "rate") {
  errorMessage.textContent = "尝试次数过多，请稍后再试";
  errorMessage.hidden = false;
}

showPasswordInput.addEventListener("change", () => {
  passwordInput.type = showPasswordInput.checked ? "text" : "password";
});

form.addEventListener("submit", async (event) => {
  event.preventDefault();
  errorMessage.hidden = true;
  form.setAttribute("aria-busy", "true");
  submitButton.disabled = true;
  submitButton.textContent = "登录中...";

  try {
    const response = await fetch(form.action, {
      method: "POST",
      headers: {
        Accept: "application/json",
      },
      body: new URLSearchParams(new FormData(form)),
      credentials: "same-origin",
    });

    if (response.ok) {
      window.location.assign("/");
      return;
    }

    if (response.status === 401) {
      errorMessage.textContent = "账号或密码不正确";
    } else if (response.status === 429) {
      errorMessage.textContent = "尝试次数过多，请稍后再试";
    } else {
      errorMessage.textContent = "登录请求失败，请重试";
    }
    errorMessage.hidden = false;
    passwordInput.focus();
  } catch {
    errorMessage.textContent = "无法连接登录服务，请重试";
    errorMessage.hidden = false;
    usernameInput.focus();
  } finally {
    form.removeAttribute("aria-busy");
    submitButton.disabled = false;
    submitButton.textContent = "登录";
  }
});
